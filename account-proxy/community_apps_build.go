package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
)

// communityAppsWorkRoot holds scratch checkouts/build trees, never served
// directly; everything a console or developer can fetch goes through S3.
const communityAppsWorkRoot = "/home/nico/revivetendo-apps-work"

// communityAppsSDKServerDir is OUR repo's build orchestrator (never the
// developer's own copy of the SDK, which only ships the parts in
// revivetendo-sdk-dist/revivetendo-sdk.zip) - copied into every build tree
// fresh so a developer can never tamper with it.
const communityAppsSDKServerDir = "/nico-pretendo-bridge/revivetendo-sdk/server"

// communityAppsSDKMakefile is likewise always injected fresh (and overwrites
// whatever, if anything, is in the developer's checkout) - it's the SDK's
// canonical build file per its own "do not edit" header.
const communityAppsSDKMakefile = "/nico-pretendo-bridge/revivetendo-sdk/Makefile"

func validateGitURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("only https:// git URLs are accepted")
	}
	if u.Host == "" {
		return fmt.Errorf("URL has no host")
	}
	return nil
}

// syncCommunityAppSource shallow-clones the app's git URL, zips it
// (excluding .git) as a moderation snapshot, and returns the checkout dir
// (caller must remove it), the commit hash, and the snapshot's S3 key.
func syncCommunityAppSource(app *communityApp, buildID int64) (checkoutDir, commit, snapshotKey string, err error) {
	if err = validateGitURL(app.GitURL); err != nil {
		return "", "", "", err
	}
	checkoutDir = filepath.Join(communityAppsWorkRoot, "sync", fmt.Sprintf("%d-%d", app.ID, buildID))
	if err = os.RemoveAll(checkoutDir); err != nil {
		return "", "", "", err
	}
	if err = os.MkdirAll(filepath.Dir(checkoutDir), 0755); err != nil {
		return "", "", "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "clone", "--depth", "1", "--", app.GitURL, checkoutDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", "", "", fmt.Errorf("git clone: %v: %s", err, out)
	}
	commitOut, err := exec.CommandContext(ctx, "git", "-C", checkoutDir, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", "", "", fmt.Errorf("git rev-parse: %w", err)
	}
	commit = strings.TrimSpace(string(commitOut))

	snapshotKey = fmt.Sprintf("sources/%d/%d.zip", app.ID, buildID)
	if err := uploadDirAsZip(checkoutDir, snapshotKey); err != nil {
		return "", "", "", fmt.Errorf("snapshot upload: %w", err)
	}
	os.RemoveAll(filepath.Join(checkoutDir, ".git"))
	return checkoutDir, commit, snapshotKey, nil
}

func uploadDirAsZip(dir, key string) error {
	c := communityAppsS3()
	if c == nil {
		return fmt.Errorf("S3 not configured")
	}
	tmp, err := os.CreateTemp("", "rvt-apps-snapshot-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	zw := zip.NewWriter(tmp)
	err = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		w, err := zw.Create(rel)
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	})
	if err != nil {
		zw.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if _, err := tmp.Seek(0, 0); err != nil {
		return err
	}
	info, err := tmp.Stat()
	if err != nil {
		return err
	}
	_, err = c.PutObject(context.Background(), communityAppsBucket, key, tmp, info.Size(), minio.PutObjectOptions{ContentType: "application/zip"})
	return err
}

func uploadFile(path, key, contentType string) error {
	c := communityAppsS3()
	if c == nil {
		return fmt.Errorf("S3 not configured")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	_, err = c.PutObject(context.Background(), communityAppsBucket, key, f, info.Size(), minio.PutObjectOptions{ContentType: contentType})
	return err
}

// buildConfig is what we inject into the sandboxed container; the
// developer's own source tree never supplies any of these.
type buildConfig struct {
	Target          string `json:"target"`
	ProductCode     string `json:"product_code"`
	UniqueID        string `json:"unique_id"`
	Category        string `json:"category"`
	RemasterVersion int    `json:"remaster_version"`
	Micro           int    `json:"micro"`
	Kind            string `json:"kind"`
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		return copyFile(p, target)
	})
}

// runCommunityAppBuild performs an entire sync+build+publish cycle for one
// build row. Runs in a goroutine; all progress/errors land in the build's
// log column so the developer (and staff, for release builds) can see them.
func runCommunityAppBuild(appID, buildID int64, kind string) {
	var logBuf strings.Builder
	logf := func(format string, a ...any) {
		fmt.Fprintf(&logBuf, format+"\n", a...)
		updateCommunityAppBuild(buildID, "building", logBuf.String(), "", "", "")
	}
	fail := func(format string, a ...any) {
		fmt.Fprintf(&logBuf, format+"\n", a...)
		updateCommunityAppBuild(buildID, "failed", logBuf.String(), "", "", "")
		log.Printf("community apps: build %d (app %d): %s", buildID, appID, fmt.Sprintf(format, a...))
	}

	app, err := getCommunityApp(appID)
	if err != nil {
		fail("could not load app: %v", err)
		return
	}

	logf("syncing %s ...", app.GitURL)
	checkoutDir, commit, snapshotKey, err := syncCommunityAppSource(app, buildID)
	if err != nil {
		fail("sync failed: %v", err)
		return
	}
	defer os.RemoveAll(checkoutDir)
	logf("synced commit %s", commit)
	updateCommunityAppBuild(buildID, "building", logBuf.String(), commit, snapshotKey, "")

	cfg := buildConfig{Target: fmt.Sprintf("app%x", app.UniqueID), ProductCode: fmt.Sprintf("CTR-N-%05X", app.UniqueID), UniqueID: fmt.Sprintf("%06X", app.UniqueID), Kind: kind}
	isUpdate := false
	switch kind {
	case "dev":
		cfg.Category = "Application"
	case "release":
		if app.CIAKey == "" {
			cfg.Category = "Application"
		} else {
			cfg.Category = "Patch"
			cfg.Micro = app.ReleaseMicro + 1
			isUpdate = true
		}
	default:
		fail("unknown build kind %q", kind)
		return
	}

	workDir := filepath.Join(communityAppsWorkRoot, "build", strconv.FormatInt(buildID, 10))
	srcDir := filepath.Join(workDir, "source")
	outDir := filepath.Join(workDir, "out")
	os.RemoveAll(workDir)
	defer os.RemoveAll(workDir)
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		fail("workdir: %v", err)
		return
	}
	if err := os.MkdirAll(outDir, 0755); err != nil {
		fail("workdir: %v", err)
		return
	}
	if err := copyTree(checkoutDir, srcDir); err != nil {
		fail("copy source: %v", err)
		return
	}
	if err := copyTree(communityAppsSDKServerDir, filepath.Join(srcDir, ".rvt-sdk")); err != nil {
		fail("copy sdk: %v", err)
		return
	}
	if err := copyFile(communityAppsSDKMakefile, filepath.Join(srcDir, "Makefile")); err != nil {
		fail("copy Makefile: %v", err)
		return
	}
	cfgBytes, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(workDir, "config.json"), cfgBytes, 0644); err != nil {
		fail("write config: %v", err)
		return
	}

	// build-ci (the sandboxed container's unprivileged user) is a different
	// uid than nico, which owns these freshly created directories.
	exec.Command("chmod", "-R", "0777", srcDir).Run()
	exec.Command("chmod", "-R", "0777", outDir).Run()

	logf("building (%s, sandboxed) ...", kind)
	buildOut, err := runSandboxedBuild(workDir)
	logf("%s", buildOut)
	if err != nil {
		fail("build failed: %v", err)
		return
	}

	switch kind {
	case "dev":
		baseKey := fmt.Sprintf("builds/%d/%d/dev.cia", app.ID, buildID)
		if err := uploadFile(filepath.Join(outDir, "dev.cia"), baseKey, "application/octet-stream"); err != nil {
			fail("upload dev build: %v", err)
			return
		}
		db.Exec(`UPDATE community_apps SET dev_build_key=$1, last_commit=$2, updated_at=NOW() WHERE id=$3`, baseKey, commit, app.ID)
		updateCommunityAppBuild(buildID, "success", logBuf.String(), commit, snapshotKey, baseKey)
	case "release":
		if isUpdate {
			key := fmt.Sprintf("builds/%d/%d/update.cia", app.ID, buildID)
			if err := uploadFile(filepath.Join(outDir, "update.cia"), key, "application/octet-stream"); err != nil {
				fail("upload update: %v", err)
				return
			}
			if err := recordCommunityAppUpdateRelease(app, key, commit); err != nil {
				fail("record update: %v", err)
				return
			}
		} else {
			key := fmt.Sprintf("builds/%d/%d/base.cia", app.ID, buildID)
			if err := uploadFile(filepath.Join(outDir, "base.cia"), key, "application/octet-stream"); err != nil {
				fail("upload base: %v", err)
				return
			}
			if err := recordCommunityAppBaseRelease(app, key, commit); err != nil {
				fail("record base: %v", err)
				return
			}
		}
		updateCommunityAppBuild(buildID, "success", logBuf.String(), commit, snapshotKey, "")
		if updated, err := getCommunityApp(app.ID); err == nil && updated.Status == "live" {
			if err := publishCommunityAppToCatalog(updated); err != nil {
				log.Printf("community apps: build %d (app %d): publish to catalog: %v", buildID, app.ID, err)
			}
		}
	}
	logf("done")
	log.Printf("community apps: build %d (app %d, %s) succeeded", buildID, appID, kind)
}

// communityBuildCIUser/GID: the unprivileged, no-login account the sandboxed
// devkitARM build runs as (see revivetendo-build-sandbox.service's firewall
// rules on the matching docker network - internet reachable, internal/
// private ranges dropped in DOCKER-USER).
var (
	communityBuildCIUser = "build-ci"
)

func buildCIUIDGID() (string, error) {
	u, err := user.Lookup(communityBuildCIUser)
	if err != nil {
		return "", fmt.Errorf("build-ci user not found (see revivetendo-build-sandbox-init.sh): %w", err)
	}
	return u.Uid + ":" + u.Gid, nil
}

// runSandboxedBuild runs the SDK's build.py against workDir/source inside a
// throwaway devkitARM container: no capabilities, non-root, its own docker
// network (revivetendo-build-net) whose DOCKER-USER firewall rules allow the
// public internet but drop RFC1918/loopback/link-local, and hard resource +
// time limits so a malicious or runaway community submission can't affect
// anything else on the host.
func runSandboxedBuild(workDir string) (string, error) {
	uidgid, err := buildCIUIDGID()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	// build-ci (not nico) owns anything it creates under /work/source and
	// /work/out; chmod them back to world-writable before exiting no matter
	// what, or the host-side cleanup (os.RemoveAll, running as nico) can't
	// remove its own build tree afterward.
	containerCmd := "export PATH=/cachebin:$DEVKITARM/bin:$DEVKITPRO/tools/bin:$PATH; " +
		"cd /work/source && python3 .rvt-sdk/build.py --source /work/source --config /work/config.json --out /work/out; " +
		"rc=$?; chmod -R 0777 /work/source /work/out 2>/dev/null; exit $rc"
	args := []string{
		"docker", "run", "--rm",
		"--network", "revivetendo-build-net",
		"--user", uidgid,
		"--cap-drop=ALL",
		"--security-opt", "no-new-privileges",
		"--pids-limit", "256",
		"--memory", "2g",
		"--cpus", "2",
		"-v", filepath.Join(workDir, "source") + ":/work/source",
		"-v", filepath.Join(workDir, "config.json") + ":/work/config.json:ro",
		"-v", filepath.Join(workDir, "out") + ":/work/out",
		"-v", "/home/nico/custom-tools/dkp-local-bin:/cachebin:ro",
		"devkitpro/devkitarm:latest", "bash", "-c", containerCmd,
	}
	cmd := exec.CommandContext(ctx, "sudo", append([]string{"-n"}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
