#!/usr/bin/env python3
"""Revivetendo build orchestrator. Runs INSIDE the sandboxed devkitARM
container (see account-proxy's communityAppsBuild) against a developer's
synced source tree. Identity fields (title id, product code, category,
version) come only from --config, which account-proxy injects and the
developer's own source tree never controls; cosmetic fields (banner name,
icon/banner/audio, save data size, extra services) come from the
developer's revivetendo-app-meta.xml.
"""
import argparse
import json
import os
import shutil
import subprocess
import sys
import xml.etree.ElementTree as ET

HERE = os.path.dirname(os.path.abspath(__file__))

# service -> (dependency module name, module title id hex). Conservative
# allowlist: unknown services in the developer's meta.xml are dropped (with
# a warning) rather than guessed at.
KNOWN_SERVICES = {
    "ac:u":     ("ac",   "0x0004013000002402"),
    "http:C":   ("http", "0x0004013000002902"),
    "soc:U":    ("soc",  "0x0004013000002202"),
    "ssl:C":    ("ssl",  "0x0004013000002c02"),
    "cfg:u":    ("cfg",  "0x0004013000001702"),
    "csnd:SND": ("csnd", "0x0004013000002702"),
    "ndsp:U":   ("dsp",  "0x0004013000001a02"),
    "cam:u":    ("cam",  "0x0004013000001802"),
    "mic:u":    ("mic",  "0x0004013000002101"),
    "news:u":   ("news", "0x0004013000002802"),
    "ptm:u":    ("ptm",  "0x0004013000002202"),
    "y2r:u":    ("y2r",  "0x0004013000002b02"),
}
BASE_SERVICES = ["APT:U", "gsp::Gpu", "gsp::Lcd", "hid:USER", "fs:USER"]


def sanitize_target(name):
    out = "".join(c for c in name.lower() if c.isalnum())[:8]
    return out or "rvtapp"


def parse_meta(source_dir):
    path = os.path.join(source_dir, "revivetendo-app-meta.xml")
    meta = {
        "bannerName": "Revivetendo App",
        "bannerDescription": "A Revivetendo community app",
        "icon": None, "banner": None, "audio": None,
        "saveDataSize": 0, "services": [],
    }
    if not os.path.isfile(path):
        print("warning: no revivetendo-app-meta.xml found, using defaults", file=sys.stderr)
        return meta
    root = ET.parse(path).getroot()
    for tag in ("bannerName", "bannerDescription", "icon", "banner", "audio"):
        el = root.find(tag)
        if el is not None and el.text:
            meta[tag] = el.text.strip()
    el = root.find("saveDataSize")
    if el is not None and el.text:
        meta["saveDataSize"] = int(el.text.strip())
    services_el = root.find("services")
    if services_el is not None:
        for s in services_el.findall("service"):
            if s.text:
                meta["services"].append(s.text.strip())
    return meta


def render_rsf(cfg, meta, out_path):
    with open(os.path.join(HERE, "app.rsf.template")) as f:
        tpl = f.read()

    extra = [s for s in dict.fromkeys(meta["services"]) if s in KNOWN_SERVICES]
    dropped = [s for s in meta["services"] if s not in KNOWN_SERVICES]
    for s in dropped:
        print(f"warning: unknown service {s!r} in revivetendo-app-meta.xml, dropped", file=sys.stderr)

    services_lines = "\n".join(f"   - {s}" for s in extra)
    deps = {}
    for s in extra:
        mod, tid = KNOWN_SERVICES[s]
        deps[mod] = tid
    deps_lines = "\n".join(f"    {mod}: {tid}" for mod, tid in deps.items())
    if not deps_lines:
        deps_lines = "    # (no extra services requested)"

    tpl = (tpl
           .replace("{{TARGET}}", cfg["target"])
           .replace("{{PRODUCT_CODE}}", cfg["product_code"])
           .replace("{{UNIQUE_ID}}", cfg["unique_id"])
           .replace("{{CATEGORY}}", cfg["category"])
           .replace("{{SAVE_DATA_SIZE}}", str(meta["saveDataSize"]))
           .replace("{{REMASTER_VERSION}}", str(cfg["remaster_version"]))
           .replace("{{SERVICES}}", services_lines)
           .replace("{{DEPENDENCIES}}", deps_lines))
    with open(out_path, "w") as f:
        f.write(tpl)


def place_asset(source_dir, meta_key, meta, dest, placeholder):
    rel = meta.get(meta_key)
    src = os.path.join(source_dir, rel) if rel else None
    if src and os.path.isfile(src) and os.path.abspath(src) != os.path.abspath(dest):
        shutil.copyfile(src, dest)
    else:
        shutil.copyfile(os.path.join(HERE, "placeholder", placeholder), dest)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--source", required=True)
    ap.add_argument("--config", required=True)
    ap.add_argument("--out", required=True)
    args = ap.parse_args()

    with open(args.config) as f:
        cfg = json.load(f)
    cfg["target"] = sanitize_target(cfg["target"])

    meta = parse_meta(args.source)

    meta_dir = os.path.join(args.source, "meta")
    os.makedirs(meta_dir, exist_ok=True)
    rsf_name = "update.rsf" if cfg["category"] == "Patch" else "app.rsf"
    render_rsf(cfg, meta, os.path.join(meta_dir, rsf_name))
    # The Makefile always wants both files present even though only one is
    # used for this run's target.
    other_rsf = "app.rsf" if rsf_name == "update.rsf" else "update.rsf"
    if not os.path.isfile(os.path.join(meta_dir, other_rsf)):
        shutil.copyfile(os.path.join(meta_dir, rsf_name), os.path.join(meta_dir, other_rsf))

    place_asset(args.source, "icon", meta, os.path.join(meta_dir, "icon.png"), "icon.png")
    place_asset(args.source, "banner", meta, os.path.join(meta_dir, "banner.png"), "banner.png")
    place_asset(args.source, "audio", meta, os.path.join(meta_dir, "audio.wav"), "audio.wav")

    with open(os.path.join(args.source, "revivetendo-generated.mk"), "w") as f:
        f.write(f'TARGET := {cfg["target"]}\n')
        f.write(f'APPNAME := {meta["bannerName"]}\n')
        f.write(f'APPDESC := {meta["bannerDescription"]}\n')
        f.write('APPPUB := Revivetendo Community\n')
        if cfg["category"] == "Patch":
            f.write(f'MICRO := {cfg["micro"]}\n')

    make_target = "update" if cfg["category"] == "Patch" else "all"
    r = subprocess.run(["make", make_target], cwd=args.source)
    if r.returncode != 0:
        sys.exit(f"make {make_target} failed with exit code {r.returncode}")

    os.makedirs(args.out, exist_ok=True)
    target = cfg["target"]
    if cfg["category"] == "Patch":
        built = os.path.join(args.source, f"{target}-update.cia")
        fixed = os.path.join(args.out, "update.cia")
        sys.path.insert(0, HERE)
        from fix_update_cia import fix_update_cia
        fix_update_cia(built, fixed)
    else:
        shutil.copyfile(os.path.join(args.source, f"{target}.cia"),
                         os.path.join(args.out, "base.cia" if cfg["kind"] == "release" else "dev.cia"))
        dsx = os.path.join(args.source, f"{target}.3dsx")
        if os.path.isfile(dsx):
            shutil.copyfile(dsx, os.path.join(args.out, "dev.3dsx"))

    print("build.py: done")


if __name__ == "__main__":
    main()
