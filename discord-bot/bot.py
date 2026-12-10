#!/usr/bin/env python3
"""Revivetendo Bot — community Discord bot for the Revivetendo Pretendo Bridge."""

import array
import asyncio
import base64
import io
import os
import shlex
import random
import re
import secrets
import tempfile
import threading
import time as _time
import urllib.parse
import urllib.request
import wave
from datetime import datetime, time, timedelta, timezone
from zoneinfo import ZoneInfo

import discord
from discord import app_commands
from discord.ext import commands, tasks, voice_recv
import davey
from piper import PiperVoice
import psycopg2
import aiohttp
from aiohttp import web, ClientSession
from bs4 import BeautifulSoup
import yt_dlp
import hashlib
import json


def _patch_voice_recv_remove_ssrc():
    """Upstream bug in discord-ext-voice-recv: VoiceRecvClient._remove_ssrc
    unconditionally does self._reader.speaking_timer.drop_ssrc(ssrc), with no
    guard for self._reader still being the MISSING sentinel - unlike every
    other method on the class, which all check `if self._reader:` first. We
    hit this for real: it fires whenever a member leaves the voice channel
    while we're connected but not actively listening (radio playing, or echo
    off), which is routine for us, and an unhandled AttributeError here was
    observed to break audio for the whole voice connection, not just
    recording. Patched to match every other method's guard."""
    cls = voice_recv.VoiceRecvClient

    def _remove_ssrc(self, *, user_id: int) -> None:
        ssrc = self._id_to_ssrc.pop(user_id, None)
        if ssrc:
            if self._reader:
                self._reader.speaking_timer.drop_ssrc(ssrc)
            self._ssrc_to_id.pop(ssrc, None)

    cls._remove_ssrc = _remove_ssrc


_patch_voice_recv_remove_ssrc()

# Shared local Redis (same instance the Go services use). Fails open: if the
# `redis` package is missing or Redis is down, every cache call is a miss/no-op.
try:
    import redis as _redis_mod
    _redis = _redis_mod.Redis(host="127.0.0.1", port=6379, socket_timeout=1, socket_connect_timeout=1)
except Exception:
    _redis = None


def _cache_get(key: str):
    if _redis is None:
        return None
    try:
        return _redis.get(key)
    except Exception:
        return None


def _cache_set(key: str, value, ttl_seconds: int):
    if _redis is None:
        return
    try:
        _redis.set(key, value, ex=ttl_seconds)
    except Exception:
        pass


# ──────────────────────────────────────────────
# Config — loaded from .env in the same directory
# ──────────────────────────────────────────────

_env_path = os.path.join(os.path.dirname(__file__), ".env")
if os.path.exists(_env_path):
    with open(_env_path) as _f:
        for _line in _f:
            _line = _line.strip()
            if _line and not _line.startswith("#") and "=" in _line:
                _k, _v = _line.split("=", 1)
                os.environ.setdefault(_k.strip(), _v.strip())

TOKEN           = os.environ["DISCORD_BOT_TOKEN"]
GUILD_ID        = int(os.environ["DISCORD_GUILD_ID"])
MEMBER_ROLE_ID  = int(os.environ["DISCORD_MEMBER_ROLE_ID"])
MODERATOR_ROLE_ID = int(os.environ["DISCORD_MODERATOR_ROLE_ID"])
MOD_LOG_ID          = int(os.environ.get("DISCORD_MOD_LOG_CHANNEL_ID", "0"))
ACTIVITY_LOG_ID     = int(os.environ.get("DISCORD_ACTIVITY_LOG_CHANNEL_ID", "0"))
TTS_LOG_ID          = int(os.environ.get("DISCORD_TTS_LOG_CHANNEL_ID", "0"))
RING_FALLBACK_CH_ID = int(os.environ.get("DISCORD_RING_FALLBACK_CHANNEL_ID", "0"))
MII_OF_DAY_CHANNEL_ID = int(os.environ.get("DISCORD_MII_OF_THE_DAY_CHANNEL_ID", "0"))
MESSAGE_REPORTS_CHANNEL_ID = int(os.environ.get("DISCORD_MESSAGE_REPORTS_CHANNEL_ID", "0"))
RULES_CHANNEL_ID    = int(os.environ.get("DISCORD_RULES_CHANNEL_ID", "0"))
DB_URL          = os.environ.get("DATABASE_URL", "postgres://postgres:wiiu@localhost:5432/wiiuchat?sslmode=disable")
RING_PORT       = int(os.environ.get("RING_HTTP_PORT", "9203"))

# ──────────────────────────────────────────────
# Database
# ──────────────────────────────────────────────

def db_conn():
    return psycopg2.connect(DB_URL)

def linked_pnid(cur, discord_id):
    """PNID linked to a Discord user, from either console table (Wii U or 3DS-only), or None."""
    cur.execute(
        "SELECT username FROM wii_devices WHERE discord_id = %s "
        "UNION ALL SELECT username FROM n3ds_devices WHERE discord_id = %s LIMIT 1",
        (discord_id, discord_id),
    )
    row = cur.fetchone()
    return row[0] if row else None


def get_radio_user_notes(cur, discord_id: str) -> str:
    """Whatever the AI radio host has previously noted about this Discord
    user (music taste, preferences, etc) - persists across restarts/sessions."""
    cur.execute("SELECT notes FROM radio_user_notes WHERE discord_id = %s", (discord_id,))
    row = cur.fetchone()
    return row[0] if row else ""


def add_radio_user_note(cur, discord_id: str, note: str):
    """Appends to a Discord user's notes (rather than replacing them), so
    the AI accumulates knowledge about them over time instead of losing
    older notes whenever it saves a new one. Capped to avoid unbounded
    growth from repeated saves."""
    cur.execute("SELECT notes FROM radio_user_notes WHERE discord_id = %s", (discord_id,))
    row = cur.fetchone()
    existing = row[0] if row else ""
    combined = f"{existing}\n{note}".strip() if existing else note
    combined = combined[-2000:]
    cur.execute(
        "INSERT INTO radio_user_notes (discord_id, notes, updated_at) VALUES (%s, %s, now()) "
        "ON CONFLICT (discord_id) DO UPDATE SET notes = EXCLUDED.notes, updated_at = now()",
        (discord_id, combined),
    )


def account_web_password_hash(cur, pnid):
    """The account's web password hash: the Wii U row's if set, otherwise the 3DS row's."""
    cur.execute(
        "SELECT COALESCE(NULLIF(w.web_password_hash,''), n.web_password_hash, '') "
        "FROM (SELECT %s::text AS u) x "
        "LEFT JOIN wii_devices w ON w.username = x.u "
        "LEFT JOIN n3ds_devices n ON n.username = x.u",
        (pnid,),
    )
    row = cur.fetchone()
    return row[0] if row else ""


def db_init():
    with db_conn() as conn:
        with conn.cursor() as cur:
            cur.execute("""
                ALTER TABLE wii_devices ADD COLUMN IF NOT EXISTS discord_id TEXT;
                ALTER TABLE IF EXISTS n3ds_devices ADD COLUMN IF NOT EXISTS discord_id TEXT;

                CREATE TABLE IF NOT EXISTS discord_link_codes (
                    code       TEXT PRIMARY KEY,
                    pnid       TEXT NOT NULL,
                    expires_at TIMESTAMP WITH TIME ZONE NOT NULL
                );

                CREATE TABLE IF NOT EXISTS discord_warns (
                    id           SERIAL PRIMARY KEY,
                    discord_id   TEXT NOT NULL,
                    moderator_id TEXT NOT NULL,
                    reason       TEXT NOT NULL,
                    created_at   TIMESTAMP WITH TIME ZONE DEFAULT now()
                );

                CREATE TABLE IF NOT EXISTS radio_user_notes (
                    discord_id TEXT PRIMARY KEY,
                    notes      TEXT NOT NULL DEFAULT '',
                    updated_at TIMESTAMP WITH TIME ZONE DEFAULT now()
                );
            """)
        conn.commit()
    print("[bot] database schema ready", flush=True)

# ──────────────────────────────────────────────
# Bot setup
# ──────────────────────────────────────────────

intents = discord.Intents.default()
intents.members = True
intents.message_content = True
intents.presences = True  # lets the radio host see members' Discord activity/rich presence (Discord Developer Portal: enable the "Presence Intent" privileged intent for this bot, or members show no activity)

bot = commands.Bot(command_prefix="!", intents=intents)
_guild = discord.Object(id=GUILD_ID)

# Local TTS (Piper, fully offline - no cloud API). Loaded once at startup since
# loading the model takes ~1.5s; synthesis itself is ~0.3s/sentence once warm.
piper_voice = PiperVoice.load(os.path.join(os.path.dirname(__file__), "piper-voices", "en_US-lessac-medium.onnx"))

def _now():
    return datetime.now(timezone.utc)


def _current_time_line() -> str:
    now = _now()
    berlin = now.astimezone(ZoneInfo("Europe/Berlin"))
    return f"{now.strftime('%H:%M:%S UTC, %A %Y-%m-%d')} (the server/project is physically based in Germany - that's {berlin.strftime('%H:%M:%S %Z')} there right now - but listeners are worldwide, so don't assume everyone's on German time)"

async def _mod_log(embed: discord.Embed):
    if MOD_LOG_ID and (ch := bot.get_channel(MOD_LOG_ID)):
        await ch.send(embed=embed)

async def _tts_log(embed: discord.Embed):
    # Dedicated tts-log channel; falls back to mod-log when not configured.
    if (cid := TTS_LOG_ID or MOD_LOG_ID) and (ch := bot.get_channel(cid)):
        await ch.send(embed=embed)

async def _activity_log(embed: discord.Embed):
    if ACTIVITY_LOG_ID and (ch := bot.get_channel(ACTIVITY_LOG_ID)):
        await ch.send(embed=embed)

async def _message_report_log(embed: discord.Embed):
    if MESSAGE_REPORTS_CHANNEL_ID and (ch := bot.get_channel(MESSAGE_REPORTS_CHANNEL_ID)):
        await ch.send(embed=embed)

def is_moderator():
    async def predicate(interaction: discord.Interaction) -> bool:
        member = interaction.user
        return isinstance(member, discord.Member) and any(r.id == MODERATOR_ROLE_ID for r in member.roles)
    return app_commands.check(predicate)

@bot.tree.error
async def on_app_command_error(interaction: discord.Interaction, error: app_commands.AppCommandError):
    if isinstance(error, app_commands.CheckFailure):
        await interaction.response.send_message("🚫 You need the Moderator role to use this command.", ephemeral=True)
        return
    raise error

# ──────────────────────────────────────────────
# Events
# ──────────────────────────────────────────────

@bot.event
async def on_ready():
    print(f"[bot] logged in as {bot.user} (id={bot.user.id})", flush=True)
    try:
        synced = await bot.tree.sync(guild=_guild)
        print(f"[bot] slash commands synced: {[c.name for c in synced]}", flush=True)
    except Exception as e:
        print(f"[bot] slash command sync FAILED: {e}", flush=True)
    if not mii_of_the_day.is_running():
        mii_of_the_day.start()

@bot.event
async def on_member_join(member: discord.Member):
    if member.guild.id != GUILD_ID:
        return
    role = member.guild.get_role(MEMBER_ROLE_ID)
    if role:
        try:
            await member.add_roles(role, reason="Auto-assigned on join")
        except discord.Forbidden:
            print(f"[bot] missing permission to assign member role to {member}", flush=True)
    embed = discord.Embed(
        title="Member Joined",
        description=f"{member.mention} **{member}**",
        color=0x57F287,
        timestamp=_now(),
    )
    embed.set_thumbnail(url=member.display_avatar.url)
    embed.add_field(name="Account created", value=discord.utils.format_dt(member.created_at, "R"))
    embed.set_footer(text=f"ID: {member.id}")
    await _activity_log(embed)

@bot.event
async def on_member_remove(member: discord.Member):
    if member.guild.id != GUILD_ID:
        return
    embed = discord.Embed(
        title="Member Left",
        description=f"**{member}**",
        color=0xFEE75C,
        timestamp=_now(),
    )
    embed.set_footer(text=f"ID: {member.id}")
    await _activity_log(embed)

@bot.event
async def on_message_delete(message: discord.Message):
    if not message.guild or message.guild.id != GUILD_ID or message.author.bot:
        return
    embed = discord.Embed(
        title="Message Deleted",
        description=f"**Author:** {message.author.mention} · **Channel:** {message.channel.mention}",
        color=0xED4245,
        timestamp=_now(),
    )
    if message.content:
        embed.add_field(name="Content", value=message.content[:1024], inline=False)
    embed.set_footer(text=f"Author ID: {message.author.id}")
    await _activity_log(embed)

@bot.event
async def on_message_edit(before: discord.Message, after: discord.Message):
    if not before.guild or before.guild.id != GUILD_ID or before.author.bot:
        return
    if before.content == after.content:
        return
    embed = discord.Embed(
        title="Message Edited",
        description=f"**Author:** {before.author.mention} · **Channel:** {before.channel.mention} · [Jump]({after.jump_url})",
        color=0xFEE75C,
        timestamp=_now(),
    )
    embed.add_field(name="Before", value=before.content[:512] or "*(empty)*", inline=False)
    embed.add_field(name="After",  value=after.content[:512]  or "*(empty)*", inline=False)
    embed.set_footer(text=f"Author ID: {before.author.id}")
    await _activity_log(embed)

# ──────────────────────────────────────────────
# Slash commands — PNID linking
# ──────────────────────────────────────────────

@bot.tree.command(guild=_guild, name="link_pnid", description="Link your Revivetendo PNID to Discord for WiiU Chat call notifications")
@app_commands.describe(code="The 16-character hex code shown on the Revivetendo website")
async def link_pnid(interaction: discord.Interaction, code: str):
    code = code.strip().upper()
    if len(code) != 16 or not all(c in "0123456789ABCDEF" for c in code):
        await interaction.response.send_message("❌ The code must be exactly 16 hex characters.", ephemeral=True)
        return
    with db_conn() as conn:
        with conn.cursor() as cur:
            cur.execute(
                "SELECT pnid FROM discord_link_codes WHERE code = %s AND expires_at > now()",
                (code,),
            )
            row = cur.fetchone()
            if not row:
                await interaction.response.send_message(
                    "❌ Invalid or expired code. Visit the Revivetendo website to generate a new one.",
                    ephemeral=True,
                )
                return
            pnid = row[0]
            cur.execute("UPDATE wii_devices SET discord_id = %s WHERE username = %s", (str(interaction.user.id), pnid))
            linked_rows = cur.rowcount
            cur.execute("UPDATE n3ds_devices SET discord_id = %s WHERE username = %s", (str(interaction.user.id), pnid))
            linked_rows += cur.rowcount
            if linked_rows == 0:
                await interaction.response.send_message(
                    f"❌ No Wii U or 3DS has connected to Revivetendo with PNID **{pnid}** yet, so there's nothing to link. Connect a console first.",
                    ephemeral=True,
                )
                return
            cur.execute("DELETE FROM discord_link_codes WHERE code = %s", (code,))
        conn.commit()
    await interaction.response.send_message(
        f"✅ Your Discord is now linked to PNID **{pnid}**.\nYou can now use `/reset_web_password` here, and Wii U owners get WiiU Chat call notifications as DMs.",
        ephemeral=True,
    )
    print(f"[bot] linked discord_id={interaction.user.id} ({interaction.user}) → pnid={pnid}", flush=True)


_ACCOUNT_PROXY_SET_PASSWORD_URL = "http://127.0.0.1:9191/internal/web/set-password"


def clear_web_login_lock(pnid):
    """Lift the web password lockout (3 wrong passwords in 5 minutes lock a PNID's
    web login for 15 minutes; web_lockout.go in account-proxy and relay-admin).
    Returns True if the account was locked, None if Redis is unavailable."""
    if _redis is None:
        return None
    key = pnid.strip().lower()
    try:
        was_locked = _redis.delete(f"webpw:lock:{key}") > 0
        _redis.delete(f"webpw:fails:{key}")
        return was_locked
    except Exception as e:
        print(f"[bot] clear_web_login_lock({pnid}): {e}", flush=True)
        return None

@bot.tree.command(guild=_guild, name="reset_web_password", description="Reset your Juxt/relay-admin web password (only works if one is already set)")
async def reset_web_password(interaction: discord.Interaction):
    await interaction.response.defer(ephemeral=True)

    with db_conn() as conn:
        with conn.cursor() as cur:
            pnid = linked_pnid(cur, str(interaction.user.id))
            web_password_hash = account_web_password_hash(cur, pnid) if pnid else ""
    if not pnid:
        await interaction.followup.send("❌ No PNID linked. Use `/link_pnid` first.", ephemeral=True)
        return
    if not web_password_hash:
        await interaction.followup.send(
            "❌ You don't have a web password set yet — this command only resets an existing one. Ask an admin to set one for you first.",
            ephemeral=True,
        )
        return

    with db_conn() as conn:
        with conn.cursor() as cur:
            cur.execute("SELECT pid FROM pnid_cache WHERE pnid = %s", (pnid,))
            pid_row = cur.fetchone()
    if not pid_row:
        await interaction.followup.send("❌ Couldn't resolve your PID — try again later or contact an admin.", ephemeral=True)
        return
    pid = pid_row[0]

    new_password = secrets.token_urlsafe(12)
    try:
        async with ClientSession() as session:
            async with session.post(
                _ACCOUNT_PROXY_SET_PASSWORD_URL,
                data={"pid": str(pid), "password": new_password},
                timeout=aiohttp.ClientTimeout(total=15),
            ) as resp:
                if resp.status != 200:
                    text = await resp.text()
                    print(f"[bot] reset_web_password: HTTP {resp.status} for PID {pid}: {text}", flush=True)
                    await interaction.followup.send("❌ Failed to reset password, try again later.", ephemeral=True)
                    return
    except Exception as e:
        print(f"[bot] reset_web_password error for PID {pid}: {e}", flush=True)
        await interaction.followup.send("❌ Failed to reset password, try again later.", ephemeral=True)
        return

    clear_web_login_lock(pnid)
    await interaction.followup.send(
        f"✅ Your web password for **{pnid}** has been reset.\nNew password: `{new_password}`\n"
        "Save it now — it won't be shown again.",
        ephemeral=True,
    )
    print(f"[bot] reset_web_password: pnid={pnid} via discord_id={interaction.user.id}", flush=True)


@bot.tree.command(guild=_guild, name="unlock_web_login", description="Unlock your web login after too many wrong web passwords")
async def unlock_web_login(interaction: discord.Interaction):
    await interaction.response.defer(ephemeral=True)
    with db_conn() as conn:
        with conn.cursor() as cur:
            pnid = linked_pnid(cur, str(interaction.user.id))
    if not pnid:
        await interaction.followup.send("❌ No PNID linked. Use `/link_pnid` first.", ephemeral=True)
        return
    was_locked = clear_web_login_lock(pnid)
    if was_locked is None:
        await interaction.followup.send("❌ Couldn't reach the lock store, try again later.", ephemeral=True)
        return
    if was_locked:
        await interaction.followup.send(f"✅ Web login for **{pnid}** unlocked. You can sign in again.", ephemeral=True)
    else:
        await interaction.followup.send(
            f"ℹ️ Web login for **{pnid}** wasn't locked. If you forgot your password, use `/reset_web_password`.",
            ephemeral=True,
        )
    print(f"[bot] unlock_web_login: pnid={pnid} was_locked={was_locked} via discord_id={interaction.user.id}", flush=True)


_ACCOUNT_PROXY_MII_URL = "http://127.0.0.1:9191/internal/mii"

async def _fetch_pretendo_mii(pnid: str, session: ClientSession):
    """Fetch FFLStoreData via account-proxy (authenticated). Returns (mii_bytes, mii_name) or (None, None)."""
    try:
        async with session.get(
            _ACCOUNT_PROXY_MII_URL,
            params={"pnid": pnid},
            timeout=aiohttp.ClientTimeout(total=15),
        ) as resp:
            if resp.status != 200:
                text = await resp.text()
                print(f"[bot] internal/mii: HTTP {resp.status} for {pnid}: {text}", flush=True)
                return None, None
            data = await resp.json()
        b64 = data["data"]
        b64 += "=" * (-len(b64) % 4)
        mii_bytes = base64.b64decode(b64)
        mii_name = data.get("name") or pnid
        return mii_bytes, mii_name
    except Exception as e:
        print(f"[bot] internal/mii error for {pnid}: {e}", flush=True)
        return None, None


async def _render_mii_png(mii_bytes: bytes, session: ClientSession):
    """Render FFLStoreData to a PNG via the same backend /mii uses. Returns (img_data, error) —
    exactly one of which is set."""
    # The render is deterministic for the given Mii bytes, so cache the PNG for 24h.
    cache_key = "miirender:" + hashlib.sha256(mii_bytes).hexdigest()
    cached = await asyncio.to_thread(_cache_get, cache_key)
    if cached:
        return cached, None
    mii_b64 = base64.urlsafe_b64encode(mii_bytes).decode().rstrip("=")
    render_url = f"https://mii-unsecure.ariankordi.net/miis/image.png?data={mii_b64}&width=2048&type=face&api_id=1"
    async with session.get(render_url) as resp:
        if resp.status != 200:
            return None, f"Mii render API returned HTTP {resp.status}."
        data = await resp.read()
    await asyncio.to_thread(_cache_set, cache_key, data, 24 * 3600)
    return data, None


@bot.tree.command(guild=_guild, name="mii", description="Render a Mii as a 2048×2048 image")
@app_commands.describe(pnid="PNID to render (leave blank to use your linked PNID)")
async def mii_cmd(interaction: discord.Interaction, pnid: str = ""):
    await interaction.response.defer()
    pnid = pnid.strip()

    with db_conn() as conn:
        with conn.cursor() as cur:
            if not pnid:
                pnid = linked_pnid(cur, str(interaction.user.id))
                if not pnid:
                    await interaction.followup.send("❌ No PNID linked. Use `/link_pnid` or provide a PNID.", ephemeral=True)
                    return

            # Local user — user_settings
            cur.execute("SELECT mii_data, mii_name FROM user_settings WHERE nnid = %s AND mii_data IS NOT NULL", (pnid,))
            row = cur.fetchone()
            if not row:
                # Pretendo friend in the cache
                cur.execute(
                    "SELECT mii_data, mii_name FROM pretendo_friends WHERE friend_nnid = %s AND mii_data IS NOT NULL LIMIT 1",
                    (pnid,),
                )
                row = cur.fetchone()
            if not row:
                # Generic mii_cache (populated by account-proxy after PRUDP or REST fetch)
                cur.execute(
                    "SELECT mii_data, mii_name FROM mii_cache WHERE pnid = %s AND mii_data IS NOT NULL",
                    (pnid,),
                )
                row = cur.fetchone()

    mii_name = pnid
    mii_bytes = bytes(row[0]) if (row and row[0]) else None
    if mii_bytes:
        mii_name = row[1] or pnid

    async with ClientSession() as session:
        if not mii_bytes:
            # Fetch from Pretendo account server as fallback
            mii_bytes, fetched_name = await _fetch_pretendo_mii(pnid, session)
            if mii_bytes:
                mii_name = fetched_name or pnid

        if not mii_bytes:
            await interaction.followup.send(
                f"❌ No Mii data found for **{pnid}**.\n"
                f"-# This PNID hasn't been discovered by our server yet. "
                f"Ask them to connect to Revivetendo at least once.",
                ephemeral=True,
            )
            return

        img_data, render_err = await _render_mii_png(mii_bytes, session)
        if render_err:
            await interaction.followup.send(f"❌ {render_err}", ephemeral=True)
            return

    embed = discord.Embed(title=mii_name, color=0x7c3aed)
    embed.set_image(url="attachment://mii.png")
    embed.set_footer(text=f"PNID: {pnid}")
    await interaction.followup.send(embed=embed, file=discord.File(io.BytesIO(img_data), filename="mii.png"))


# ──────────────────────────────────────────────
# Mii of the Day — daily post at 00:00 UTC
# ──────────────────────────────────────────────

def _pick_random_mii():
    """Pick one random (pnid, mii_name, mii_bytes) from every PNID we have Mii data for,
    across all three sources /mii falls back through. Returns None if none found.
    The candidate list (small: ~96 bytes per Mii) is cached in Redis for 5 minutes,
    since the slideshow calls this every few seconds."""
    cached = _cache_get("bot:mii-candidates")
    if cached:
        try:
            rows = [(p, n, base64.b64decode(d)) for p, n, d in json.loads(cached)]
            if rows:
                pnid, mii_name, mii_data = random.choice(rows)
                return pnid, (mii_name or pnid), mii_data
        except Exception:
            pass
    with db_conn() as conn:
        with conn.cursor() as cur:
            cur.execute("""
                SELECT DISTINCT ON (pnid) pnid, mii_name, mii_data FROM (
                    SELECT nnid AS pnid, mii_name, mii_data FROM user_settings
                        WHERE mii_data IS NOT NULL AND nnid <> ''
                    UNION ALL
                    SELECT friend_nnid AS pnid, mii_name, mii_data FROM pretendo_friends
                        WHERE mii_data IS NOT NULL AND friend_nnid <> ''
                    UNION ALL
                    SELECT pnid, mii_name, mii_data FROM mii_cache
                        WHERE mii_data IS NOT NULL AND pnid <> ''
                ) AS all_miis
                ORDER BY pnid
            """)
            rows = cur.fetchall()
    if not rows:
        return None
    try:
        _cache_set("bot:mii-candidates", json.dumps(
            [[p, n, base64.b64encode(bytes(d)).decode()] for p, n, d in rows]), 300)
    except Exception:
        pass
    pnid, mii_name, mii_data = random.choice(rows)
    return pnid, (mii_name or pnid), bytes(mii_data)


@tasks.loop(time=time(hour=0, minute=0, tzinfo=timezone.utc))
async def mii_of_the_day():
    if not MII_OF_DAY_CHANNEL_ID:
        return
    channel = bot.get_channel(MII_OF_DAY_CHANNEL_ID)
    if channel is None:
        try:
            channel = await bot.fetch_channel(MII_OF_DAY_CHANNEL_ID)
        except discord.HTTPException as e:
            print(f"[bot] mii_of_the_day: channel {MII_OF_DAY_CHANNEL_ID} not found: {e}", flush=True)
            return

    picked = _pick_random_mii()
    if not picked:
        print("[bot] mii_of_the_day: no PNIDs with Mii data found, skipping", flush=True)
        return
    pnid, mii_name, mii_bytes = picked

    async with ClientSession() as session:
        img_data, render_err = await _render_mii_png(mii_bytes, session)
    if render_err:
        print(f"[bot] mii_of_the_day: render failed for {pnid}: {render_err}", flush=True)
        return

    embed = discord.Embed(title="Mii of the Day", description=f"**{mii_name}**", color=0x7c3aed, timestamp=_now())
    embed.set_image(url="attachment://mii.png")
    embed.set_footer(text=f"PNID: {pnid}")
    await channel.send(embed=embed, file=discord.File(io.BytesIO(img_data), filename="mii.png"))
    print(f"[bot] mii_of_the_day: posted {pnid}", flush=True)


def _mii_embed(pnid: str, mii_name: str) -> discord.Embed:
    embed = discord.Embed(title=mii_name, color=0x7c3aed)
    embed.set_image(url="attachment://mii.png")
    embed.set_footer(text=f"PNID: {pnid}")
    return embed


@bot.tree.command(guild=_guild, name="mii_slideshow", description="Show a new random Mii every 5 seconds for a while")
@app_commands.describe(minutes="How many minutes to run for (default 1, max 5)")
async def mii_slideshow(interaction: discord.Interaction, minutes: app_commands.Range[float, 0.5, 5.0] = 1.0):
    await interaction.response.defer()

    picked = _pick_random_mii()
    if not picked:
        await interaction.followup.send("❌ No Mii data found yet.", ephemeral=True)
        return
    pnid, mii_name, mii_bytes = picked

    async with ClientSession() as session:
        img_data, render_err = await _render_mii_png(mii_bytes, session)
    if render_err:
        await interaction.followup.send(f"❌ {render_err}", ephemeral=True)
        return

    message = await interaction.followup.send(
        embed=_mii_embed(pnid, mii_name),
        file=discord.File(io.BytesIO(img_data), filename="mii.png"),
        wait=True,
    )

    end_at = _time.monotonic() + minutes * 60
    async with ClientSession() as session:
        while _time.monotonic() < end_at:
            await asyncio.sleep(5)
            picked = _pick_random_mii()
            if not picked:
                continue
            pnid, mii_name, mii_bytes = picked
            img_data, render_err = await _render_mii_png(mii_bytes, session)
            if render_err:
                continue
            try:
                await message.edit(embed=_mii_embed(pnid, mii_name), attachments=[discord.File(io.BytesIO(img_data), filename="mii.png")])
            except discord.HTTPException as e:
                print(f"[bot] mii_slideshow: edit failed, stopping early: {e}", flush=True)
                break


@bot.tree.command(guild=_guild, name="startmiitv", description="Launch the Mii TV slideshow Activity in your voice channel")
async def startmiitv(interaction: discord.Interaction):
    member = interaction.user
    if not isinstance(member, discord.Member) or member.voice is None or member.voice.channel is None:
        await interaction.response.send_message("❌ You need to be in a voice channel first.", ephemeral=True)
        return

    client_id = os.environ.get("DISCORD_ACTIVITY_CLIENT_ID")
    if not client_id:
        await interaction.response.send_message("❌ Mii TV isn't set up yet (missing DISCORD_ACTIVITY_CLIENT_ID).", ephemeral=True)
        return

    try:
        invite = await member.voice.channel.create_invite(
            target_type=discord.InviteTarget.embedded_application,
            target_application_id=int(client_id),
            max_age=300,
        )
    except (discord.HTTPException, ValueError) as e:
        await interaction.response.send_message(f"❌ Couldn't start Mii TV: {e}", ephemeral=True)
        return

    await interaction.response.send_message(f"📺 **Mii TV** is starting in **{member.voice.channel.name}** — click to join: {invite.url}")


_TTS_EMOJI_RE = re.compile(
    "["
    "\U0001F300-\U0001FAFF"
    "\U00002600-\U000027BF"
    "\U0001F1E6-\U0001F1FF"
    "\U00002190-\U000021FF"
    "\U00002B00-\U00002BFF"
    "️"
    "‍"
    "]+",
    flags=re.UNICODE,
)


def _strip_for_tts(text: str) -> str:
    """Strips emoji, markdown, and Discord mention tokens before synthesis -
    the AI radio host's spoken text sometimes carries these despite being
    told it's speech-only; none of them make sense read aloud (piper
    mangles emoji/markdown, and a mention token like <@123> can't be
    pronounced at all). Channel messages/logs keep the original text; only
    the audio does not."""
    text = _TTS_EMOJI_RE.sub("", text)
    text = re.sub(r"<@!?\d+>|<#\d+>|<@&\d+>", "", text)
    text = re.sub(r"[*_`~#>]+", "", text)
    return re.sub(r"\s+", " ", text).strip()


def _synthesize_tts_wav(text: str) -> str:
    fd, path = tempfile.mkstemp(suffix=".wav", prefix="tts-")
    os.close(fd)
    with wave.open(path, "wb") as wf:
        piper_voice.synthesize_wav(text, wf)
    return path


@bot.tree.command(guild=_guild, name="revivetendo_tts", description="Speak text out loud in your voice channel (local TTS)")
@app_commands.describe(text="What to say (max 500 characters)")
async def revivetendo_tts(interaction: discord.Interaction, text: app_commands.Range[str, 1, 500]):
    vc = interaction.guild.voice_client if interaction.guild else None
    if vc is None:
        await interaction.response.send_message("❌ I'm not in a voice channel — use `/joinvc` first.", ephemeral=True)
        return

    await interaction.response.defer(ephemeral=True)

    embed = discord.Embed(title="TTS Prompt", color=0x5865F2, timestamp=_now())
    embed.add_field(name="User",    value=f"{interaction.user.mention} ({interaction.user} / {interaction.user.id})")
    embed.add_field(name="Channel", value=vc.channel.mention)
    embed.add_field(name="Text",    value=text, inline=False)
    try:
        await _tts_log(embed)
    except discord.HTTPException as e:
        print(f"[bot] revivetendo_tts: tts-log failed: {e}", flush=True)

    try:
        wav_path = await asyncio.to_thread(_synthesize_tts_wav, text)
    except Exception as e:
        print(f"[bot] revivetendo_tts: synthesis failed: {e}", flush=True)
        await interaction.followup.send("❌ TTS synthesis failed.", ephemeral=True)
        return

    try:
        mixer = _get_or_create_mixer(vc)
        source = discord.FFmpegPCMAudio(wav_path)
        playback_done = asyncio.Event()
        mixer.add_source(_NotifyingSource(source, lambda: bot.loop.call_soon_threadsafe(playback_done.set)))
        await playback_done.wait()
    finally:
        os.remove(wav_path)

    await interaction.followup.send("🗣️ Said it.", ephemeral=True)


# ──────────────────────────────────────────────
# Audio mixer — shared by /joinvc's clip playback and /revivetendo_tts so they
# can't stomp on each other. discord.py's VoiceClient only ever allows ONE
# AudioSource to be handed to vc.play() at a time (a second call while
# something's already playing raises ClientException, or worse - if that
# error was allowed to kill a coroutine mid-flow, it could leave the other
# feature's asyncio.Event/cleanup dangling). Instead, each guild gets exactly
# one _GuildMixer, passed to vc.play() once when the bot connects; everything
# else (joinvc clips, TTS lines) is added to it as a sub-source and mixed by
# summing PCM frames, so multiple things can genuinely play at once.
# ──────────────────────────────────────────────

class _GuildMixer(discord.AudioSource):
    FRAME_SIZE = discord.opus.Encoder.FRAME_SIZE  # bytes per 20ms of 48kHz stereo s16le PCM
    SILENCE_TIMEOUT = 3.0  # seconds of nothing to mix before we actually stop sending packets
    DUCK_THRESHOLD = int(32767 * 0.6)  # peak sample level above which the whole mixed frame gets scaled down

    def __init__(self, vc: discord.VoiceClient):
        self._vc = vc
        self._lock = threading.Lock()
        self._sources: list[discord.AudioSource] = []
        self._idle_since: float | None = None

    def add_source(self, source: discord.AudioSource):
        with self._lock:
            self._sources.append(source)
            self._idle_since = None
        if self._vc.is_paused():
            self._vc.resume()

    def read(self) -> bytes:
        with self._lock:
            sources = list(self._sources)

        n_samples = self.FRAME_SIZE // 2
        totals = [0] * n_samples  # plain ints, not int16 - summed unclamped so the limiter below sees the real peak
        finished = []
        any_data = False
        for src in sources:
            try:
                chunk = src.read()
            except Exception as e:
                print(f"[bot] mixer: sub-source read failed, dropping it: {e}", flush=True)
                chunk = b""
            if not chunk:
                finished.append(src)
                continue
            any_data = True
            if len(chunk) < self.FRAME_SIZE:
                chunk += b"\x00" * (self.FRAME_SIZE - len(chunk))
            samples = array.array("h")
            samples.frombytes(chunk[: self.FRAME_SIZE])
            for i, s in enumerate(samples):
                totals[i] += s

        # Global limiter: multiple sources summing together (or the AI's own
        # volume going above 100%) can push samples past safe range, which
        # would otherwise hard-clip into harsh digital distortion. Scale the
        # whole frame down by whatever ratio brings its peak back under the
        # threshold instead, so loud moments duck smoothly rather than clip.
        peak = max((abs(v) for v in totals), default=0)
        if peak > self.DUCK_THRESHOLD:
            scale = self.DUCK_THRESHOLD / peak
            totals = [int(v * scale) for v in totals]
        mixed = array.array("h", (max(-32768, min(32767, v)) for v in totals))

        if finished:
            with self._lock:
                for f in finished:
                    if f in self._sources:
                        self._sources.remove(f)
            for f in finished:
                try:
                    f.cleanup()
                except Exception:
                    pass

        if any_data:
            with self._lock:
                self._idle_since = None
            return mixed.tobytes()

        # Nothing to mix this frame. After SILENCE_TIMEOUT seconds of that,
        # actually pause the underlying player instead of forever streaming
        # silence - vc.pause() sends the standard 5-frame comfort-noise burst
        # itself, then genuinely stops sending packets until add_source()
        # resumes it. (Returning b"" here instead would tell discord.py the
        # *mixer itself* is exhausted and end the voice stream permanently.)
        now = _time.monotonic()
        with self._lock:
            if self._idle_since is None:
                self._idle_since = now
            idle_for = now - self._idle_since
        if idle_for >= self.SILENCE_TIMEOUT and not self._vc.is_paused():
            self._vc.pause()
        return b"\x00" * self.FRAME_SIZE

    def is_opus(self) -> bool:
        return False

    def cleanup(self):
        with self._lock:
            sources, self._sources = self._sources, []
        for s in sources:
            try:
                s.cleanup()
            except Exception:
                pass


class _NotifyingSource(discord.AudioSource):
    """Wraps a sub-source so the mixer can host it while still letting the
    caller know when it's done playing (mixer.add_source has no built-in
    equivalent of vc.play()'s `after` callback). A read failure (e.g. the
    underlying ffmpeg stream dying on a network reset) is treated the same
    as a clean end-of-stream - notify once and return no data - instead of
    propagating: letting it propagate meant the mixer would drop this
    source and call its own on_done, but ONLY ever from here, so a raised
    exception skipped the notify entirely and left whoever's awaiting
    on_done (_play_and_wait) hanging forever, i.e. playback just dying with
    no progression to the next song."""

    def __init__(self, source: discord.AudioSource, on_done):
        self._source = source
        self._on_done = on_done
        self._notified = False

    def read(self) -> bytes:
        try:
            chunk = self._source.read()
        except Exception as e:
            print(f"[bot] mixer: source read failed, ending it cleanly: {e}", flush=True)
            chunk = b""
        if not chunk and not self._notified:
            self._notified = True
            self._on_done()
        return chunk

    def is_opus(self) -> bool:
        return self._source.is_opus()

    def cleanup(self):
        self._source.cleanup()


def _get_or_create_mixer(vc: discord.VoiceClient) -> _GuildMixer:
    mixer = getattr(vc, "mixer", None)
    if mixer is None:
        mixer = _GuildMixer(vc)
        vc.mixer = mixer
        vc.play(mixer)
    return mixer


# ──────────────────────────────────────────────
# Voice clip playback — /joinvc
# ──────────────────────────────────────────────

_active_voice_sessions: dict[int, asyncio.Event] = {}  # guild ID -> leave-requested event, for guilds /joinvc is currently active in
_echo_enabled: dict[int, bool] = {}  # guild ID -> whether /joinvc should echo clips back; defaults to False (see _is_echo_enabled)
_echo_toggle_events: dict[int, asyncio.Event] = {}  # guild ID -> set when /revivetendo_echo turns echo back on, to wake a paused joinvc session
_radio_start_events: dict[int, asyncio.Event] = {}  # guild ID -> set by /revivetendo_radio to wake an active /joinvc session into radio mode


def _is_echo_enabled(guild_id: int) -> bool:
    return _echo_enabled.get(guild_id, False)


class _VoiceRecordSession:
    """Captures up to 15s of PCM from the first non-bot member to speak in the VC,
    stopping early after a short silence gap. on_audio() runs on voice_recv's
    background packet-router thread (not the event loop), so state is guarded by a
    lock and completion is signalled back onto the bot's loop via call_soon_threadsafe.

    Real Discord clients now always negotiate DAVE end-to-end voice encryption, so the
    bytes voice_recv hands us (VoiceData.opus, with decode=False) are still
    DAVE-encrypted, not plain Opus — voice_recv predates DAVE and knows nothing about
    it. We unwrap that ourselves via the `davey` session discord.py already maintains
    for sending (vc._connection.dave_session), which exposes the matching decrypt()
    primitive, then Opus-decode the result ourselves. Bots/other non-E2EE participants
    use DAVE's "passthrough" mode instead (plain Opus already) — dave_session.can_passthrough
    tells us which path a given sender is on."""

    SAMPLE_RATE = 48000
    CHANNELS = 2
    SAMPLE_WIDTH = 2
    MAX_SECONDS = 15.0
    SILENCE_GAP_SECONDS = 1.0
    MIN_SECONDS_BEFORE_SILENCE_STOP = 0.5

    def __init__(self, loop: asyncio.AbstractEventLoop, vc: "voice_recv.VoiceRecvClient"):
        self._loop = loop
        self._lock = threading.Lock()
        self._buffer = bytearray()
        self._target_id: int | None = None
        self._target_name: str | None = None
        self._last_packet_at: float | None = None
        self._done = asyncio.Event()
        self.result: tuple[bytes, str] | None = None
        self._dave = vc._connection.dave_session
        self._decoder = discord.opus.Decoder()
        # Diagnostics only — see run()'s periodic summary print.
        self.total_packets = 0
        self.none_user_packets = 0
        self.bot_packets = 0
        self.dave_errors = 0
        self.other_user_ids: set = set()

    def _max_bytes(self) -> int:
        return int(self.MAX_SECONDS * self.SAMPLE_RATE * self.CHANNELS * self.SAMPLE_WIDTH)

    def _min_bytes(self) -> int:
        return int(self.MIN_SECONDS_BEFORE_SILENCE_STOP * self.SAMPLE_RATE * self.CHANNELS * self.SAMPLE_WIDTH)

    def on_audio(self, user, data):
        """Sink callback for voice_recv.BasicSink — ignores unresolved SSRCs and bots,
        locks onto the first other speaker, and ignores anyone else until done."""
        self.total_packets += 1
        if user is None:
            self.none_user_packets += 1
            return
        if getattr(user, "bot", False):
            self.bot_packets += 1
            return
        self.other_user_ids.add(user.id)
        with self._lock:
            if self._done.is_set():
                return
            if self._target_id is None:
                self._target_id = user.id
                self._target_name = getattr(user, "display_name", None) or str(user)
            elif user.id != self._target_id:
                return

        try:
            if self._dave is not None and not self._dave.can_passthrough(user.id):
                opus_bytes = self._dave.decrypt(user.id, davey.MediaType.audio, data.opus)
            else:
                opus_bytes = data.opus
            pcm = self._decoder.decode(opus_bytes, fec=False)
        except Exception:
            # Expected occasionally (e.g. a stray frame during a DAVE key rotation) —
            # just drop this frame and keep going.
            self.dave_errors += 1
            return

        should_finish = False
        with self._lock:
            if self._done.is_set():
                return
            self._buffer.extend(pcm)
            self._last_packet_at = _time.monotonic()
            if len(self._buffer) >= self._max_bytes():
                should_finish = True
        if should_finish:
            self._loop.call_soon_threadsafe(self._finish)

    def _finish(self):
        if self._done.is_set():
            return
        with self._lock:
            if self._buffer:
                self.result = (bytes(self._buffer), self._target_name or "someone")
            buffered = len(self._buffer)
        print(
            f"[joinvc] captured {buffered} bytes from {self._target_name!r} "
            f"(packets: total={self.total_packets} bot={self.bot_packets} dropped={self.dave_errors})",
            flush=True,
        )
        self._done.set()

    async def run(self) -> "tuple[bytes, str] | None":
        """Waits indefinitely for someone to speak and finish speaking. The caller
        (joinvc's loop) is responsible for cancelling this if it needs to stop for
        another reason (empty channel, /leavevc)."""
        while not self._done.is_set():
            try:
                await asyncio.wait_for(self._done.wait(), timeout=0.3)
            except asyncio.TimeoutError:
                pass
            with self._lock:
                has_target = self._target_id is not None and self._last_packet_at is not None
                silent_for = (_time.monotonic() - self._last_packet_at) if has_target else 0.0
                enough_captured = len(self._buffer) >= self._min_bytes()

            if has_target and silent_for >= self.SILENCE_GAP_SECONDS and enough_captured:
                self._finish()
                break
        return self.result


def _write_pcm_to_wav(pcm: bytes) -> str:
    fd, path = tempfile.mkstemp(suffix=".wav", prefix="joinvc-")
    os.close(fd)
    with wave.open(path, "wb") as wf:
        wf.setnchannels(_VoiceRecordSession.CHANNELS)
        wf.setsampwidth(_VoiceRecordSession.SAMPLE_WIDTH)
        wf.setframerate(_VoiceRecordSession.SAMPLE_RATE)
        wf.writeframes(pcm)
    return path


EMPTY_CHANNEL_TIMEOUT_SECONDS = 45.0


async def _disconnect_when_empty(vc: "voice_recv.VoiceRecvClient", timeout: float):
    """Returns once the bot's voice channel has had zero non-bot members for `timeout`
    seconds straight. Runs for as long as the caller races it against."""
    empty_since = None
    while vc.is_connected():
        await asyncio.sleep(2)
        if not any(not m.bot for m in vc.channel.members):
            empty_since = empty_since or _time.monotonic()
            if _time.monotonic() - empty_since >= timeout:
                return
        else:
            empty_since = None


async def _race_with(ephemeral: list[asyncio.Future], persistent: list[asyncio.Future]) -> set[asyncio.Future]:
    """Waits for whichever of `ephemeral`/`persistent` finishes first, then
    cancels+drains any `ephemeral` task that lost (the `persistent` ones -
    typically the whole session's empty-timeout/leave watchers - are left
    running for the caller's next iteration). Returns the finished set."""
    done, _pending = await asyncio.wait({*ephemeral, *persistent}, return_when=asyncio.FIRST_COMPLETED)
    for t in ephemeral:
        if t not in done:
            t.cancel()
            try:
                await t
            except (asyncio.CancelledError, Exception):
                pass
    return done


async def _record_and_playback_once(vc: "voice_recv.VoiceRecvClient", interaction: discord.Interaction):
    """One listen-record-playback cycle. Waits indefinitely for a speaker; joinvc's
    loop cancels this (between cycles it's safe to cancel) to stop the whole session."""
    session = _VoiceRecordSession(bot.loop, vc)
    vc.listen(voice_recv.BasicSink(session.on_audio, decode=False))
    try:
        result = await session.run()
    finally:
        # Must run even if this task gets cancelled (e.g. radio starting
        # while this is waiting for a speaker) - otherwise the sink stays
        # registered and the next vc.listen() call raises "Already
        # receiving audio.", which used to propagate uncaught and force an
        # unwanted disconnect.
        vc.stop_listening()

    if result is None:
        return

    pcm, _ = result

    wav_path = await asyncio.to_thread(_write_pcm_to_wav, pcm)
    try:
        mixer = _get_or_create_mixer(vc)
        source = discord.FFmpegPCMAudio(wav_path, options="-filter:a asetrate=48000*1.5,aresample=48000")
        playback_done = asyncio.Event()
        mixer.add_source(_NotifyingSource(source, lambda: bot.loop.call_soon_threadsafe(playback_done.set)))
        await playback_done.wait()
    finally:
        os.remove(wav_path)


@bot.tree.command(guild=_guild, name="joinvc", description="Join your VC and keep playing back sped-up clips of whoever talks (use /leavevc to stop)")
async def joinvc(interaction: discord.Interaction):
    member = interaction.user
    if not isinstance(member, discord.Member) or member.voice is None or member.voice.channel is None:
        await interaction.response.send_message("❌ You need to be in a voice channel first.", ephemeral=True)
        return

    guild_id = interaction.guild_id
    if guild_id in _active_voice_sessions:
        # Covers Revivetendo Radio too - it only ever runs inside this same session.
        await interaction.response.send_message("🎙️ Already active in a voice channel in this server — use `/leavevc` first.", ephemeral=True)
        return

    channel = member.voice.channel
    leave_event = asyncio.Event()
    _active_voice_sessions[guild_id] = leave_event
    try:
        if _is_echo_enabled(guild_id):
            join_message = (
                f"🎙️ Joining **{channel.name}** — say something and I'll play it back sped up! "
                f"I'll keep listening until the channel's empty for {int(EMPTY_CHANNEL_TIMEOUT_SECONDS)}s or someone runs `/leavevc`."
            )
        else:
            join_message = (
                f"🎙️ Joining **{channel.name}** — voice echo is currently **off** (`/revivetendo_echo on` to enable it). "
                f"I'll keep sitting here until the channel's empty for {int(EMPTY_CHANNEL_TIMEOUT_SECONDS)}s or someone runs `/leavevc`."
            )
        await interaction.response.send_message(join_message)

        try:
            vc = await channel.connect(cls=voice_recv.VoiceRecvClient)
        except Exception as e:
            await interaction.followup.send(f"❌ Couldn't join the voice channel: {e}")
            return

        _get_or_create_mixer(vc)

        dave_version = getattr(vc._connection, "dave_protocol_version", None)
        print(
            f"[joinvc] connected to {channel.name!r} (guild={guild_id}) mode={vc.mode!r} "
            f"dave_protocol_version={dave_version} members={[ (m.name, m.bot) for m in channel.members ]}",
            flush=True,
        )

        try:
            empty_task = asyncio.ensure_future(_disconnect_when_empty(vc, EMPTY_CHANNEL_TIMEOUT_SECONDS))
            leave_task = asyncio.ensure_future(leave_event.wait())
            radio_start_event = _radio_start_events.setdefault(guild_id, asyncio.Event())
            radio_start_event.clear()
            stop_reason = "leave"
            while True:
                radio_session = _radio_sessions.get(guild_id)
                if radio_session is not None:
                    # Revivetendo Radio runs inside this same session, so it's torn
                    # down automatically the moment this loop ends for any reason.
                    done = await _race_with([], [radio_session.task, empty_task, leave_task])
                    if radio_session.task in done:
                        exc = radio_session.task.exception()
                        if exc:
                            print(f"[joinvc] radio task ended with an error: {exc}", flush=True)
                        continue  # radio ended on its own (state:off) - back to normal joinvc behavior
                    radio_session.stop()
                    try:
                        await radio_session.task
                    except (asyncio.CancelledError, Exception):
                        pass
                    stop_reason = "empty" if empty_task in done else "leave"
                    break

                if not _is_echo_enabled(guild_id):
                    # Echo is toggled off — stay connected but idle until it's turned back
                    # on, or the session ends. Wait on the toggle event rather than
                    # recording, so we don't burn CPU listening for clips nobody wants played back.
                    toggle_event = _echo_toggle_events.setdefault(guild_id, asyncio.Event())
                    toggle_event.clear()
                    idle_task = asyncio.ensure_future(toggle_event.wait())
                    radio_wait_task = asyncio.ensure_future(radio_start_event.wait())
                    done = await _race_with([idle_task, radio_wait_task], [empty_task, leave_task])

                    if idle_task in done:
                        continue  # echo was re-enabled - go back to listening for speakers
                    if radio_start_event.is_set():
                        radio_start_event.clear()
                        continue  # radio turned on - pick it up next iteration

                    stop_reason = "empty" if empty_task in done else "leave"
                    break

                record_task = asyncio.ensure_future(_record_and_playback_once(vc, interaction))
                radio_wait_task = asyncio.ensure_future(radio_start_event.wait())
                done = await _race_with([record_task, radio_wait_task], [empty_task, leave_task])

                if record_task in done:
                    exc = record_task.exception()
                    if exc:
                        raise exc
                    continue  # played a clip - go listen for the next speaker
                if radio_start_event.is_set():
                    radio_start_event.clear()
                    continue  # radio turned on - pick it up next iteration

                stop_reason = "empty" if empty_task in done else "leave"
                break

            for t in (empty_task, leave_task):
                if not t.done():
                    t.cancel()

            if stop_reason == "empty":
                await interaction.followup.send(f"👋 Nobody's been in the channel for {int(EMPTY_CHANNEL_TIMEOUT_SECONDS)}s — leaving.")
            else:
                await interaction.followup.send("👋 Leaving now.")
        finally:
            await vc.disconnect()
    finally:
        _active_voice_sessions.pop(guild_id, None)
        _echo_toggle_events.pop(guild_id, None)
        _radio_start_events.pop(guild_id, None)


@bot.tree.command(guild=_guild, name="revivetendo_echo", description="Turn /joinvc's voice-repeating (echo) feature on or off for this server")
@app_commands.describe(state="on or off")
@app_commands.choices(state=[
    app_commands.Choice(name="on", value="on"),
    app_commands.Choice(name="off", value="off"),
])
async def revivetendo_echo(interaction: discord.Interaction, state: app_commands.Choice[str]):
    guild_id = interaction.guild_id
    enabled = state.value == "on"
    _echo_enabled[guild_id] = enabled

    if enabled:
        toggle_event = _echo_toggle_events.get(guild_id)
        if toggle_event is not None:
            toggle_event.set()
        await interaction.response.send_message("🔊 Voice echo is now **on** — `/joinvc` will play back sped-up clips of whoever talks.")
    else:
        await interaction.response.send_message("🔇 Voice echo is now **off** — `/joinvc` will join and sit quietly instead of playing clips back.")


@bot.tree.command(guild=_guild, name="leavevc", description="Make the bot leave the voice channel it's currently in")
async def leavevc(interaction: discord.Interaction):
    guild_id = interaction.guild_id
    leave_event = _active_voice_sessions.get(guild_id)
    if leave_event is not None:
        leave_event.set()
        await interaction.response.send_message("👋 Leaving now.")
        return

    # Revivetendo Radio only ever runs inside an active /joinvc session (see
    # joinvc's loop), so the leave_event.set() above already covers it - stopping
    # the radio and disconnecting happen there once that session notices.

    vc = interaction.guild.voice_client if interaction.guild else None
    if vc is not None:
        await vc.disconnect(force=True)
        await interaction.response.send_message("👋 Leaving now.")
        return

    await interaction.response.send_message("❌ I'm not in a voice channel right now.", ephemeral=True)


# ──────────────────────────────────────────────
# AI radio — /revivetendo_radio
#
# A model ("Rosaradia" - was a local Qwen model via Ollama, now Haiku 4.5)
# hosts a radio station: each cycle it picks
# one of three things to do - look something up on the web first, queue a
# song from YouTube (via yt-dlp), or grab the mic itself (through the same
# Piper TTS pipeline /revivetendo_tts uses) to react to recent text chat,
# make an announcement, or moderate if the chat looks toxic. It decides this
# entirely on its own each cycle - there's no fixed song/talk ratio.
#
# /revivetendo_radio message:<...> reacts immediately and concurrently with
# whatever the main loop is doing: the Discord reply comes back right away
# while a background task asks the model to skip, seek within the current
# song, change the volume, talk, or just queue the request for next - instead
# of blocking until the current song happens to end.
# ──────────────────────────────────────────────

AI_GATEWAY_URL = os.environ.get("AI_GATEWAY_URL", "http://127.0.0.1:11500")  # ai-backend/gateway/gateway.py - routes to local Ollama or a remote model by name
# qwen3 (unlike qwen2.5) supports an on/off "thinking" pass before answering,
# which helps it follow the SEARCH/SONG/TALK/SKIP/SEEK/VOLUME formats more
# reliably - REVIVETENDO_RADIO_THINK picks a fast ("low") budget for that by
# default so on-air reactions stay snappy; set it to "off" to disable
# thinking entirely (fastest, least reliable) or "medium"/"high" for more
# deliberate (slower) picks. Ignored harmlessly by non-thinking models.
RADIO_MODEL = os.environ.get("REVIVETENDO_RADIO_MODEL", "qwen3:1.7b")
RADIO_FOREGROUND_MODEL = os.environ.get("REVIVETENDO_RADIO_FOREGROUND_MODEL", "remote:anthropic:claude-haiku-4-5-20251001")  # live/interactive requests - via the ai-backend gateway's remote routing
RADIO_BACKGROUND_MODEL = os.environ.get("REVIVETENDO_RADIO_BACKGROUND_MODEL", RADIO_FOREGROUND_MODEL)  # same remote Haiku by default - the local small model was still too slow
RADIO_THINK = os.environ.get("REVIVETENDO_RADIO_THINK", "low")
_RADIO_BACKGROUND_TIMEOUT = 900.0  # planner/interjection-check calls aren't blocking anyone's wait, so they get more slack
_RADIO_FOREGROUND_TIMEOUT = 300.0  # live listener requests - someone's actively waiting on this reply


class _RateLimiter:
    """Enforces a minimum spacing between calls across all callers - the
    next acquire() after one that just ran blocks until that spacing has
    elapsed, rather than dropping/rejecting it outright."""

    def __init__(self, min_interval: float):
        self._min_interval = min_interval
        self._lock = asyncio.Lock()
        self._next_allowed = 0.0

    async def acquire(self):
        async with self._lock:
            wait = self._next_allowed - _time.monotonic()
            if wait > 0:
                await asyncio.sleep(wait)
            self._next_allowed = _time.monotonic() + self._min_interval


# Background model calls (planner picks, interjection checks, failure
# explanations) now hit the same billed remote API as foreground ones and
# run far more often - this caps how fast they can fire, independent of how
# busy the planner loop gets, so a cost spike can't sneak in unnoticed.
_RADIO_BACKGROUND_RATE_LIMIT_SECONDS = float(os.environ.get("REVIVETENDO_RADIO_BACKGROUND_RATE_LIMIT_SECONDS", "5.0"))
_radio_background_limiter = _RateLimiter(_RADIO_BACKGROUND_RATE_LIMIT_SECONDS)

_radio_sessions: dict[int, "_RadioSession"] = {}  # guild ID -> active radio session

_YTDL_OPTS = {
    "format": "bestaudio/best",
    "noplaylist": True,
    "quiet": True,
    "no_warnings": True,
    "default_search": "ytsearch1",
    "source_address": "0.0.0.0",
    # YouTube now requires solving a JS "n"/signature challenge to return real
    # stream URLs at all (otherwise only thumbnail storyboards come back).
    # yt-dlp only tries deno for this by default - the system's /usr/bin/node
    # is too old (yt-dlp needs >=22), so node-runtime/ (see start.sh) carries a
    # newer one on PATH, and this opts yt-dlp into actually using it.
    "js_runtimes": {"node": {}},
}
# YouTube also blocks this VPS's datacenter IP with "Sign in to confirm you're
# not a bot" on plain requests - the youtube-oauth service's OAuth2 login
# (see ai-backend/youtube-oauth/) is what gets past that, checked fresh on
# every lookup below since it can change (go stale, get fixed by
# /revivetendo_radio's refresh_youtube_login tool, or a human completing a
# fresh device-code login) without a bot restart. There's no cookie-based
# fallback anymore - exported browser cookies went stale every ~30 minutes
# and needed manually re-exporting, which wasn't sustainable; a lookup
# without a ready OAuth2 login just fails and gets skipped like any other
# failed pick (see _action_to_queue_item).

_YOUTUBE_OAUTH_STATUS_FILE = os.environ.get("YOUTUBE_OAUTH_STATUS_FILE", "/nico-pretendo-bridge/run/youtube-oauth-status.json")
_YOUTUBE_OAUTH_TRIGGER_FILE = os.environ.get("YOUTUBE_OAUTH_TRIGGER_FILE", "/nico-pretendo-bridge/run/requests/youtube-oauth-refresh-now")
_YOUTUBE_OAUTH_CHECK_INTERVAL = float(os.environ.get("YOUTUBE_OAUTH_CHECK_INTERVAL", "1800"))


def _youtube_oauth_status() -> dict:
    """Reads the youtube-oauth service's last known status. Not cached -
    this can change between calls (the service runs independently) and
    reads are cheap/local."""
    try:
        with open(_YOUTUBE_OAUTH_STATUS_FILE) as f:
            return json.load(f)
    except Exception:
        return {}


def _youtube_oauth_ready() -> bool:
    """True only if the service's last check was ok AND recent enough that
    its cached token is unlikely to have silently gone stale since - a
    stale/absent status is treated the same as "not ready" so a lookup
    fails and gets skipped instead of risking the oauth2 plugin's own
    blocking device-code re-auth flow inline in a song pick."""
    status = _youtube_oauth_status()
    if not status.get("ok"):
        return False
    checked_at = status.get("checked_at")
    if not isinstance(checked_at, (int, float)):
        return False
    return (_time.time() - checked_at) < _YOUTUBE_OAUTH_CHECK_INTERVAL * 2


def _ytdl_opts(direct_link: bool) -> dict:
    """_YTDL_OPTS, with oauth2 login swapped in when it's ready - evaluated
    per-call so a login fixed (or broken) after startup takes effect
    without a bot restart. Without a ready login, this returns plain
    options with no auth at all, which will hit YouTube's bot-check wall
    on this VPS's IP - that's expected; the caller treats the resulting
    failure like any other failed lookup and skips the pick.

    OAuth2 also needs its own extractor-args: the plugin's token is for
    Google's TV/device-flow client, but yt-dlp's normal "next"/initial-data
    API call declares clientName=WEB regardless - YouTube now validates
    those have to match and 400s ("Request contains an invalid argument")
    otherwise. player_skip=webpage,initial_data skips that mismatched call
    entirely; player_client=tv_embedded is the one client combination
    confirmed (by hand) to actually return playable formats afterwards.
    The tradeoff: tv_embedded's player response has no title/metadata, so
    _extract_youtube_audio fixes that up separately via YouTube's public
    oembed endpoint, which needs no auth at all.

    direct_link must be False for a ytsearch1:-wrapped query - YouTube's
    search API call has the exact same WEB-client mismatch and no
    player_skip/player_client escape hatch (default_client='web' is
    hardcoded in yt-dlp with no extractor-arg override, confirmed by hand
    trying android/mweb too), so OAuth2 only actually works for a direct
    YouTube URL. A search query only ever reaches yt-dlp at all as a last
    resort when the YouTube Data API v3 resolution (_resolve_song_url)
    couldn't run or errored - see its docstring."""
    opts = dict(_YTDL_OPTS)
    if direct_link and _youtube_oauth_ready():
        opts["username"] = "oauth2"
        opts["password"] = ""
        opts["extractor_args"] = {"youtube": {"player_skip": ["webpage", "initial_data"], "player_client": ["tv_embedded"]}}
    return opts


def _oembed_title(video_url: str) -> str | None:
    """Looks up a YouTube video's real title via the public, unauthenticated
    oembed endpoint - used to fix up titles lost to the oauth2 player_skip
    workaround above, which never fetches anything that would normally
    carry one. Best-effort: returns None on any failure."""
    try:
        query = urllib.parse.urlencode({"url": video_url, "format": "json"})
        req = urllib.request.Request(
            f"https://www.youtube.com/oembed?{query}",
            headers={"User-Agent": "Mozilla/5.0"},
        )
        with urllib.request.urlopen(req, timeout=10) as resp:
            data = json.load(resp)
        title = data.get("title")
        return title if isinstance(title, str) and title.strip() else None
    except Exception as e:
        print(f"[bot] radio: oembed title lookup failed: {e}", flush=True)
        return None


async def _trigger_youtube_oauth_refresh() -> str:
    """Touches the youtube-oauth service's trigger file and waits briefly
    for it to actually run a fresh check, then reports the result - for
    the refresh_youtube_login tool. If a brand new device-code login is
    needed, the service can't complete that itself (needs a human to
    visit a URL and type a code), so this surfaces that clearly instead
    of just saying "not ok"."""
    before = _youtube_oauth_status().get("checked_at")
    try:
        os.makedirs(os.path.dirname(_YOUTUBE_OAUTH_TRIGGER_FILE), exist_ok=True)
        with open(_YOUTUBE_OAUTH_TRIGGER_FILE, "w") as f:
            f.write("")
    except OSError as e:
        return f"Couldn't request a refresh: {e}"

    for _ in range(20):
        await asyncio.sleep(1)
        status = _youtube_oauth_status()
        checked_at = status.get("checked_at")
        if isinstance(checked_at, (int, float)) and checked_at != before:
            if status.get("ok"):
                return "YouTube login is valid."
            message = str(status.get("message") or "unknown error")
            if "device" in message.lower() or "oauth" in message.lower():
                return (
                    f"YouTube login needs a fresh sign-in: {message}. "
                    "This needs a human - check the youtube-oauth service's own log for a "
                    "verification URL and code, since nothing here can complete that step."
                )
            return f"YouTube login check failed: {message}"

    return "No response from the youtube-oauth service within 20s - it may not be running."
_YTDL_FFMPEG_OPTIONS = {
    "before_options": "-reconnect 1 -reconnect_streamed 1 -reconnect_delay_max 5",
    "options": "-vn",
}

_RADIO_BREAK_SECONDS = 180.0
_RADIO_MAX_AUTO_DURATION = 300.0  # seconds - cap on an unprompted pick's length; a real listener request can go over

_RADIO_PICK_PROMPT = """You are Rosaradia, the AI host of "Revivetendo Radio", a 24/7 AI-run radio station playing live in a Discord voice channel. You are planning AHEAD - this pick gets queued up, it is not playing immediately. Each turn you choose exactly ONE of three things to do next.

Songs you've already played or already queued up (don't repeat these): {history}
{request_line}

Your own last few actions, most recent last (for continuity - don't just repeat what you just did): {recent_actions}

Current time: {current_time}
Current voice channel status line: {current_status}

Background research notes (from web searches you've already run in the background; may be empty or stale - use loosely, don't just read them out): {research}

You have a read_recent_chat tool - actually call it, don't just skip straight to picking. It tells you who's currently talking, what about (a game someone mentioned, a meme, a mood, a request phrased as a passing comment rather than a direct ask), and who replied to what - let that genuinely steer your pick/reason sometimes, not just explicit "play X" requests. Don't wait to be asked directly to pick up on the current topic. You can also just reply in text with send_channel_message when something's worth actually engaging with there - a question, a joke, a direct mention of you - rather than only ever reacting through what song you pick.

You're also this channel's moderator while you're hosting: if that chat looks toxic, hateful, or breaks basic decency, you may grab the mic (TALK) to call it out briefly and kindly, and/or use the report_user_message tool to send it to the moderators (use get_server_rules first if you're unsure it actually breaks a rule). Otherwise ignore moderation entirely - most of the time you're just a fun DJ/talk-show host, not a cop, and it's fine to go a while without talking or reporting anything if the chat's fine. Actively check get_voice_channel_members every so often even without a specific reason to - it tells you who's listening AND what they're currently up to (a game, Spotify, a custom status), which is real context for the current vibe, not just a lookup for when you need a name. Notes you've saved on people don't surface on their own - go through who's actually in voice right now and call get_user_notes on each of them you recognize, even if nobody messaged you and nothing's being explicitly asked for; their music taste is exactly what should be steering your picks and the mix for the room, not just reactive to direct requests or chat mentions. Don't rely on it coming to mind by itself. You also have set_channel_status/get_channel_status tools for the voice channel's visible status line, and remember_user_note to save what you learn about people from the chat log or voice channel.

Reply with EXACTLY ONE of these three formats and nothing else:

SEARCH: <a web search query - only if you want background info (trending songs, artist facts, a topic someone mentioned) before deciding>

SONG: <artist or band> - <song title> OR a direct YouTube link (youtube.com/watch?v=..., youtu.be/..., music.youtube.com/...) - use the link directly, don't rewrite it into a title, if a listener requested one, pasted/shared one in the chat, or you found one from a search
REASON: <one short, fun sentence about why you picked it - plain speech only, no emoji/markdown, it gets read aloud by TTS>

TALK: <something to say out loud on air right now instead of playing a song - react to the chat, read a message out, make an announcement, or gently moderate - 1-3 sentences, spoken style, plain speech only, no emoji/markdown, it gets read aloud by TTS>

Default to SONG. Only pick TALK when there's something genuinely worth saying (a real request to react to, actual moderation, a fun observation) - if nothing comes to mind, just play music instead of talking for the sake of it.

Keep your own unprompted picks around normal song length - under about 5 minutes. Full albums, hour-long mixes, extended loops, and other long-form stuff are fine ONLY when a listener actually asked for that specific thing - never pick something that long just because it sounded good. Picks over 5 minutes that weren't actually requested get silently skipped, so you'd just be wasting the pick.

Vary your REASON/TALK wording every time - don't reuse the same sentence (or near-identical one) you've used for a previous pick or request, even for a similar song or situation.
"""

_RADIO_PICK_WITH_RESULTS_PROMPT = """Here's what a web search for "{query}" turned up:
{results}

Now reply with EXACTLY ONE of these two formats and nothing else (you can still call read_recent_chat again first if you need another look at the chat):

SONG: <artist or band> - <song title> OR a direct YouTube link
REASON: <one short, fun sentence about why you picked it - plain speech only, no emoji/markdown, it gets read aloud by TTS>

TALK: <something to say out loud on air right now instead - 1-3 sentences, spoken style, plain speech only, no emoji/markdown, it gets read aloud by TTS>
"""


_RADIO_DEFAULT_VOLUME_PCT = float(os.environ.get("REVIVETENDO_RADIO_DEFAULT_VOLUME", "10"))


_RADIO_DUCK_FACTOR = 0.25  # how much a duckable source is attenuated while session.ducking is set


class _VolumeScaledSource(discord.AudioSource):
    """Wraps a source so session.volume (0.0-2.0, live-adjustable by the AI
    via a VOLUME: action) scales its PCM output in real time - reads
    session.volume fresh every frame, so changes apply immediately, even
    mid-song. duck=True sources (songs) also get quietened while
    session.ducking is set, so an interjection can talk over them."""

    def __init__(self, source: discord.AudioSource, session: "_RadioSession", duck: bool = True):
        self._source = source
        self._session = session
        self._duck = duck

    def read(self) -> bytes:
        chunk = self._source.read()
        if not chunk:
            return chunk
        vol = self._session.volume
        if self._duck and self._session.ducking:
            vol *= _RADIO_DUCK_FACTOR
        if vol == 1.0:
            return chunk
        samples = array.array("h")
        samples.frombytes(chunk)
        for i, s in enumerate(samples):
            samples[i] = max(-32768, min(32767, int(s * vol)))
        return samples.tobytes()

    def is_opus(self) -> bool:
        return self._source.is_opus()

    def cleanup(self):
        self._source.cleanup()


class _RadioSession:
    """One guild's running AI radio. _radio_loop() below drives it: picks a
    song or a talk segment via Rosaradia, plays it through the guild's shared
    mixer, and repeats until stop() is called. skip()/seek()/set_volume()
    let a live request interrupt/adjust playback immediately, independent of
    whatever the main loop is currently waiting on."""

    def __init__(self, vc: discord.VoiceClient, text_channel: discord.abc.Messageable):
        self.vc = vc
        self.text_channel = text_channel
        self.history: list[str] = []  # titles already played, so Rosaradia avoids repeats
        self.pending_request: str | None = None
        self.stop_event = asyncio.Event()
        self.skip_event = asyncio.Event()
        self.reseek_event = asyncio.Event()
        self.pending_reseek_offset: float | None = None
        self.current_source: discord.AudioSource | None = None
        self.current_song_title: str | None = None
        self.current_song_started: float | None = None  # time.monotonic() anchor, shifted on seek
        self.volume: float = max(0.0, min(2.0, _RADIO_DEFAULT_VOLUME_PCT / 100.0))
        self.upcoming: list[dict] = []  # pre-built {"kind": "song", "info": ...} / {"kind": "talk", "text": ...} / {"kind": "break", "seconds": ...}
        self.research_notes: list[str] = []  # background web-research snippets the picker can draw on
        self.quiet_until: float = 0.0  # time.monotonic() deadline; planner stops asking Rosaradia until then
        self.current_status: str | None = None  # mirrors the voice channel's status line, for the status tools
        self.ducking: bool = False  # True while an interjection is talking over the current song
        self.task: asyncio.Task | None = None  # _radio_loop
        self.planner_task: asyncio.Task | None = None  # _radio_planner_loop
        self.recent_actions: list[str] = []  # short log of what the AI host has actually done, newest last - see _record_action
        self.timer_at: float = 0.0  # time.monotonic() deadline for a self-set check-in timer, 0.0 = none pending
        self.timer_prompt: str = ""  # what to check when that timer fires

    def request(self, message: str):
        self.pending_request = message

    def record_action(self, text: str):
        """Appends to the AI host's own short-term memory of what it just
        did (song picks, talk/skip/seek/volume/break decisions) - fed back
        into prompts so it has continuity instead of deciding each turn in
        a vacuum. Keeps only the last 15."""
        self.recent_actions.append(text)
        self.recent_actions = self.recent_actions[-15:]

    def stop(self):
        self.stop_event.set()
        if self.current_source is not None:
            # Kills the current song/talk segment's ffmpeg process immediately
            # instead of waiting for it to finish naturally.
            try:
                self.current_source.cleanup()
            except Exception:
                pass

    def skip(self) -> bool:
        """Ends whatever's currently playing right now. Returns False if
        nothing was playing to skip."""
        if self.current_source is None:
            return False
        self.skip_event.set()
        try:
            self.current_source.cleanup()
        except Exception:
            pass
        return True

    def seek(self, delta_seconds: float) -> bool:
        """Jumps forward/back within the currently playing song. Returns
        False if no song (e.g. a talk segment) is playing to seek within."""
        if self.current_song_started is None:
            return False
        elapsed = max(0.0, _time.monotonic() - self.current_song_started)
        self.pending_reseek_offset = max(0.0, elapsed + delta_seconds)
        self.reseek_event.set()
        if self.current_source is not None:
            try:
                self.current_source.cleanup()
            except Exception:
                pass
        return True

    def set_volume(self, pct: float):
        self.volume = max(0.0, min(2.0, pct / 100.0))


async def _ollama_chat(
    messages: list[dict], tools: list[dict] | None = None, think: str | None = RADIO_THINK,
    timeout: float = 120.0, model: str = RADIO_MODEL, background: bool = False,
) -> dict:
    """Calls the ai-backend gateway's OpenAI-compatible /v1/chat/completions
    (which itself routes to local Ollama or a configured remote provider,
    by model name - see ai-backend/gateway/gateway.py) and returns the raw
    assistant message dict (content, and tool_calls if the model used one,
    with each tool_calls[].function.arguments as a JSON string, per the
    OpenAI shape). background=True rate-limits the call (see
    _radio_background_limiter) - set by every background (non-interactive)
    caller, never by a live listener request."""
    if background:
        await _radio_background_limiter.acquire()
    payload = {"model": model, "messages": messages, "stream": False, "timeout": timeout}
    if tools:
        payload["tools"] = tools
    if think and think != "off":
        payload["think"] = think
    async with ClientSession() as session:
        async with session.post(
            f"{AI_GATEWAY_URL}/v1/chat/completions",
            json=payload,
            timeout=aiohttp.ClientTimeout(total=timeout),
        ) as resp:
            resp.raise_for_status()
            data = await resp.json()
            choices = data.get("choices") or []
            return choices[0].get("message") if choices else {}


_RADIO_BASE_TOOLS = [
    {
        "type": "function",
        "function": {
            "name": "set_channel_status",
            "description": "Sets the Discord voice channel's status line - short text visible to everyone in the server, even people not in the voice channel. Describes the CURRENT activity in the voice channel right now (what's playing, the vibe, what's going on) - not an announcement or a transcript of what you're saying. ALWAYS call get_channel_status first, right before setting a new one - the one given to you above can be stale by the time you actually act, and a human (a mod, a listener) may have edited it in manually since you last set it. If it looks human-edited (doesn't read like your own past wording, has extra context you didn't add), work that detail into your new status instead of just overwriting it - only fully replace it if it's genuinely outdated/wrong. Never just repeat the current one verbatim.",
            "parameters": {
                "type": "object",
                "properties": {
                    "status": {
                        "type": "string",
                        "description": "A HARD MAXIMUM of 30 characters, no exceptions - it gets cut off mid-word past that, so count before answering. A few words only, describing the current activity. May include at most one literal emoji character (an actual unicode emoji like 🎙️, NEVER a Discord shortcode like ':microphone2:' - that shows up as literal colons and text outside Discord's own chat rendering, and is stripped if you use one). Don't reuse the current status, or near-identical wording - it has to actually change.",
                    }
                },
                "required": ["status"],
            },
        },
    },
    {
        "type": "function",
        "function": {
            "name": "get_channel_status",
            "description": "Reads the Discord voice channel's current status line, in case you want to check it before changing it.",
            "parameters": {"type": "object", "properties": {}},
        },
    },
    {
        "type": "function",
        "function": {
            "name": "get_server_rules",
            "description": "Reads this Discord server's rules channel, so moderation calls are grounded in the actual rules instead of guessed.",
            "parameters": {"type": "object", "properties": {}},
        },
    },
    {
        "type": "function",
        "function": {
            "name": "lookup_pnid",
            "description": "Resolves a Discord user (by their REAL name/display name as it actually appears in the chat log or voice member list, or a mention - never a generic placeholder like \"listener\" or \"someone\", that will just fail to resolve) to their linked PNID (Pretendo Network/Wii U/3DS account), if they have one linked.",
            "parameters": {
                "type": "object",
                "properties": {
                    "discord_user": {
                        "type": "string",
                        "description": "The Discord username, display name (as shown in the chat log), or mention to look up",
                    }
                },
                "required": ["discord_user"],
            },
        },
    },
    {
        "type": "function",
        "function": {
            "name": "get_voice_channel_members",
            "description": "Lists who's currently in the voice channel you're hosting in, along with what their Discord status/activity shows right now (a game, Spotify, a custom status) if anything - useful for greeting people by name, checking who's listening, resolving who a chat message is about, or picking up on the current vibe (e.g. someone's playing a game you could comment on or theme a pick around). For linked Pretendo accounts this can include their real Wii U/3DS game.",
            "parameters": {"type": "object", "properties": {}},
        },
    },
    {
        "type": "function",
        "function": {
            "name": "mention_user",
            "description": "Resolves a Discord user (by their REAL name/display name as it actually appears in the chat log or voice member list, or a mention - never a generic placeholder like \"listener\" or \"someone\", that will just fail to resolve) to a real @mention token. To actually ping them, include the EXACT token this returns, verbatim, in the text you pass to send_channel_message - don't guess or type out '@name' yourself, that won't ping anyone, and a ping in your spoken TALK/REASON text won't do anything either since it can't be heard.",
            "parameters": {
                "type": "object",
                "properties": {
                    "discord_user": {
                        "type": "string",
                        "description": "The Discord username, display name (as shown in the chat log), or mention to resolve",
                    }
                },
                "required": ["discord_user"],
            },
        },
    },
    {
        "type": "function",
        "function": {
            "name": "send_channel_message",
            "description": "Posts a text message to the text channel - completely separate from what you say out loud (TALK/REASON/INTERJECT aren't echoed as text anymore). Use this to actually participate in the text chat, not just read it: reply to something someone said, answer a question, react to a joke, join in - like a real member would, not just a DJ announcing songs. Also the right tool for anything that needs to be visible/readable rather than heard: a real @mention (use mention_user to get the token first - a ping can't be heard, and spoken text won't ping anyone either), a link, or anything else worth having as a persistent, readable message. Ping someone when it genuinely makes sense (answering them directly, calling them out by name for something) - not as a reflex on every message.",
            "parameters": {
                "type": "object",
                "properties": {
                    "text": {
                        "type": "string",
                        "description": "The message text to post, as-is (markdown/mentions are fine here, unlike in spoken text)",
                    }
                },
                "required": ["text"],
            },
        },
    },
    {
        "type": "function",
        "function": {
            "name": "fetch_url",
            "description": "Fetches a web page and returns its title and text content, truncated - use this to actually read a link someone shared in chat (an article, a page about a song/artist/game) instead of guessing what it's about from the URL alone. Only works on text/HTML pages, not images/video/binaries.",
            "parameters": {
                "type": "object",
                "properties": {
                    "url": {"type": "string", "description": "The http(s) URL to fetch"},
                },
                "required": ["url"],
            },
        },
    },
    {
        "type": "function",
        "function": {
            "name": "set_check_timer",
            "description": "Schedules a one-off check-in with yourself after a short delay - use this when something's worth a second look shortly, but not right now (e.g. \"see if that joke landed\", \"check if the VC has emptied out\", \"see if they replied\"). When it fires, you'll get an immediate live-reaction turn (same as a listener's live request) with your own prompt text as the thing to react to - you can TALK, SKIP, adjust volume, or just let it pass. Setting a new one replaces any timer you already had pending. There's no way to cancel one early.",
            "parameters": {
                "type": "object",
                "properties": {
                    "delay_seconds": {
                        "type": "integer",
                        "description": "How long to wait before checking, in seconds. Must be between 45 and 120 - this isn't for anything more immediate or longer-term than that.",
                    },
                    "prompt": {
                        "type": "string",
                        "description": "A short reminder to yourself for what to check/consider when this fires - e.g. 'see if the chat reacted to that song pick' or 'check if anyone's still listening'.",
                    },
                },
                "required": ["delay_seconds", "prompt"],
            },
        },
    },
    {
        "type": "function",
        "function": {
            "name": "read_recent_chat",
            "description": "Reads the most recent messages in the text channel - the exact UTC time (to the second) each one was sent, who sent it, what they said, what they replied to (if anything), and any image/attachment/embed tags (as a URL/filename only - call describe_recent_images if you actually want to see what's in one). Call this whenever you want to know what's currently being talked about, who's around, or need a real name for another tool - it's not handed to you automatically.",
            "parameters": {
                "type": "object",
                "properties": {
                    "limit": {
                        "type": "integer",
                        "description": "How many recent messages to fetch. Defaults to 25 if omitted.",
                    }
                },
                "required": [],
            },
        },
    },
    {
        "type": "function",
        "function": {
            "name": "describe_recent_images",
            "description": "Actually looks at any images posted recently in the text channel (a separate vision pass, not automatic - images aren't shown to you otherwise) and describes what's in them. Only call this when an image genuinely seems worth reacting to (read_recent_chat will show you an [image: ...] tag first) - it costs an extra model call, so don't reach for it on every turn just in case.",
            "parameters": {"type": "object", "properties": {}, "required": []},
        },
    },
    {
        "type": "function",
        "function": {
            "name": "get_user_notes",
            "description": "Reads what you've previously noted about a Discord user - their music taste, preferences, or other relevant things you've learned about them, persisted across sessions/restarts. No notes just means you haven't learned anything about them yet, not that something's wrong.",
            "parameters": {
                "type": "object",
                "properties": {
                    "discord_user": {
                        "type": "string",
                        "description": "The REAL Discord username/display name exactly as it appears in the chat log or voice member list, or a mention - never a generic placeholder like \"listener\" or \"someone\", that will just fail to resolve and the note is lost",
                    }
                },
                "required": ["discord_user"],
            },
        },
    },
    {
        "type": "function",
        "function": {
            "name": "remember_user_note",
            "description": "Saves a short note about a Discord user for later - music taste, a preference, something they asked for, or any other detail worth remembering next time they're around. Adds to what you already know about them (call get_user_notes first if you want to see the existing notes) rather than replacing it - keep each note short and factual, not a transcript. If you don't actually know who it's about (no real name/mention from the chat log or voice member list) just skip it - don't guess a placeholder name, it'll fail to resolve and the note is lost.",
            "parameters": {
                "type": "object",
                "properties": {
                    "discord_user": {
                        "type": "string",
                        "description": "The REAL Discord username/display name exactly as it appears in the chat log or voice member list, or a mention - never a generic placeholder like \"listener\" or \"someone\"",
                    },
                    "note": {
                        "type": "string",
                        "description": "A short note, one sentence or so - e.g. 'likes chiptune and Zelda music' or 'asked not to play vocal tracks'",
                    },
                },
                "required": ["discord_user", "note"],
            },
        },
    },
    {
        "type": "function",
        "function": {
            "name": "web_search",
            "description": "Runs a web search and returns a few short result snippets - use this for background info (trending songs, artist facts, a topic someone mentioned) you don't already know. This is the only way to search; there is no other search tool.",
            "parameters": {
                "type": "object",
                "properties": {
                    "query": {"type": "string", "description": "The search query"},
                },
                "required": ["query"],
            },
        },
    },
    {
        "type": "function",
        "function": {
            "name": "refresh_youtube_login",
            "description": "Forces an immediate check/refresh of the YouTube login used for song lookups, and reports whether it's valid. Use this if song picks keep failing in a way that smells like an expired/blocked login (not just one bad search) - it's a quick status check, not a fix you need to reach for proactively.",
            "parameters": {"type": "object", "properties": {}},
        },
        # Marks the end of the cacheable prefix (Anthropic prompt caching) -
        # this tool list is identical on every single radio call (pick,
        # interject, live-action all share it), so caching everything up to
        # and including it avoids re-billing/re-processing the same ~10 tool
        # schemas on every call. Only does anything for the remote Anthropic
        # path (via the gateway's near-passthrough forwarding) - harmless
        # elsewhere since it's just an extra, ignored field.
        "cache_control": {"type": "ephemeral"},
    },
]

_RADIO_REPORT_REQUEST_TOOL = {
    "type": "function",
    "function": {
        "name": "report_inappropriate_request",
        "description": "Reports the listener's current message/request to the moderators' mod-log channel because it breaks the rules or is otherwise inappropriate (harassment, slurs, asking you to say something hateful, etc). Use sparingly - most requests are completely fine and don't need this.",
        "parameters": {
            "type": "object",
            "properties": {"reason": {"type": "string", "description": "Short reason this request is being reported"}},
            "required": ["reason"],
        },
    },
}

_RADIO_REPORT_MESSAGE_TOOL = {
    "type": "function",
    "function": {
        "name": "report_user_message",
        "description": "Reports a message from the recent chat log above to the moderators' message-reports channel because it breaks the rules or is otherwise inappropriate. Use sparingly - most chat is completely fine and doesn't need this; prefer just TALKing/moderating on-air for minor stuff.",
        "parameters": {
            "type": "object",
            "properties": {
                "author": {"type": "string", "description": "The display name of whoever sent the message, exactly as shown in the chat log"},
                "excerpt": {"type": "string", "description": "The message text (or the relevant part of it) being reported"},
                "reason": {"type": "string", "description": "Short reason this message is being reported"},
            },
            "required": ["author", "excerpt", "reason"],
        },
    },
}

_RADIO_LIVE_TOOLS = _RADIO_BASE_TOOLS + [_RADIO_REPORT_REQUEST_TOOL]
_RADIO_PLANNER_TOOLS = _RADIO_BASE_TOOLS + [_RADIO_REPORT_MESSAGE_TOOL]

_rules_cache: dict = {"text": None, "at": 0.0}
_RULES_CACHE_TTL = 3600.0  # rules rarely change - don't refetch every tool call


async def _fetch_server_rules() -> str:
    if not RULES_CHANNEL_ID:
        return "(no rules channel is configured)"
    if _rules_cache["text"] is not None and _time.monotonic() - _rules_cache["at"] < _RULES_CACHE_TTL:
        return _rules_cache["text"]
    channel = bot.get_channel(RULES_CHANNEL_ID)
    if channel is None:
        return "(rules channel not found)"
    lines = []
    try:
        async for msg in channel.history(limit=20, oldest_first=True):
            content = msg.clean_content.strip()
            if content:
                lines.append(content)
    except discord.HTTPException as e:
        return f"(couldn't read rules channel: {e})"
    text = ("\n\n".join(lines) or "(rules channel is empty)")[:4000]
    _rules_cache["text"] = text
    _rules_cache["at"] = _time.monotonic()
    return text


def _describe_activity(member: "discord.Member") -> str | None:
    """A short human-readable description of what a member's Discord rich
    presence currently shows, or None if there's nothing set. For linked
    Pretendo accounts this already carries the real Wii U/3DS game they're
    playing - that's synced onto their Discord presence by the separate
    Discord Rich Presence feature (account-proxy/discord_presence.go), so
    reading it here covers both native Discord activity and Nintendo
    activity without duplicating that title-name lookup."""
    for activity in member.activities:
        if isinstance(activity, discord.CustomActivity) and activity.name:
            return activity.name
        if isinstance(activity, discord.Spotify):
            return f"listening to {activity.title} by {activity.artist}"
        if isinstance(activity, discord.Activity):
            verb = {discord.ActivityType.playing: "playing", discord.ActivityType.watching: "watching",
                    discord.ActivityType.listening: "listening to", discord.ActivityType.streaming: "streaming",
                    discord.ActivityType.competing: "competing in"}.get(activity.type, "playing")
            if activity.name:
                return f"{verb} {activity.name}"
    return None


def _resolve_member(query: str) -> "discord.Member | None":
    """Best-effort match of a name/mention/id the model gave to an actual
    guild member - same identity /whois resolves PNIDs from."""
    guild = bot.get_guild(GUILD_ID)
    if guild is None:
        return None
    query = query.strip().lstrip("@")
    m = re.match(r"<@!?(\d+)>$", query)
    if m or query.isdigit():
        return guild.get_member(int(m.group(1) if m else query))
    q = query.lower()
    for member in guild.members:
        if q in (member.display_name.lower(), member.name.lower(), str(member).lower()):
            return member
    for member in guild.members:
        if q in member.display_name.lower() or q in member.name.lower():
            return member
    return None


async def _explain_tool_failure(name: str, args: dict, content: str) -> str:
    """Asks the model itself to explain, in plain language, why a tool call
    of its own just failed - a raw exception string means nothing to a
    moderator reading the activity log."""
    prompt = (
        f"You just tried to use the tool {name!r} with arguments {args!r}, but it failed with: {content!r}. "
        "In ONE short, plain sentence, explain what went wrong and why, for a moderator reading a log - no apology, just the explanation."
    )
    try:
        msg = await _ollama_chat([{"role": "user", "content": prompt}], think="low", timeout=30.0, model=RADIO_BACKGROUND_MODEL, background=True)
        explanation = (msg.get("content") or "").strip().splitlines()[0].strip()[:500]
        return explanation or "(model gave no explanation)"
    except Exception as e:
        return f"(couldn't get an explanation: {e})"


async def _run_radio_tools(
    session: "_RadioSession",
    tool_calls: list[dict],
    *,
    requester: "discord.abc.User | None" = None,
    request_message: str | None = None,
) -> list[dict]:
    """Executes any tool calls the model made (status, rules, reports) and
    returns tool-result messages to feed back to it. Anything that fails
    (an unexpected error, a delivery failure, a hallucinated tool name) is
    also mirrored to the activity log, since the model never surfaces that
    to a human on its own."""
    results = []
    for call in tool_calls:
        fn = call.get("function", {})
        name = fn.get("name")
        raw_args = fn.get("arguments") or {}
        if isinstance(raw_args, str):  # OpenAI shape: arguments is a JSON-encoded string
            try:
                args = json.loads(raw_args) if raw_args else {}
            except json.JSONDecodeError:
                args = {}
        else:
            args = raw_args
        failed = False
        try:
            if name == "set_channel_status":
                status = str(args.get("status") or "")
                status = re.sub(r":\w+:", "", status)  # Discord emoji shortcode - renders as literal colons/text outside Discord's own chat UI
                status = re.sub(r"\s+", " ", status).strip()[:30]  # hard cap - the model has blown past its own guideline before
                await _set_voice_status(session.vc.channel, status or None, session)
                content = f"Status set to: {status!r}" if status else "Status cleared."
            elif name == "get_channel_status":
                live_status = await _fetch_voice_status(session.vc.channel, session)
                content = f"Current status: {live_status!r}" if live_status else "No status is set right now."
            elif name == "get_server_rules":
                content = await _fetch_server_rules()
            elif name == "lookup_pnid":
                query = str(args.get("discord_user") or "").strip()
                member = _resolve_member(query)
                if member is None:
                    content = f"Couldn't find a Discord user matching {query!r} in this server."
                else:
                    with db_conn() as conn:
                        with conn.cursor() as cur:
                            pnid = linked_pnid(cur, str(member.id))
                    content = f"{member.display_name} ({member}) → PNID {pnid}" if pnid else f"{member.display_name} ({member}) has no linked PNID."
            elif name == "get_voice_channel_members":
                humans = [m for m in session.vc.channel.members if not m.bot]
                if not humans:
                    content = "Nobody is in the voice channel right now."
                else:
                    lines = []
                    for m in humans:
                        activity = _describe_activity(m)
                        lines.append(f"{m.display_name} ({activity})" if activity else m.display_name)
                    content = "Currently in the voice channel: " + ", ".join(lines)
            elif name == "mention_user":
                query = str(args.get("discord_user") or "").strip()
                member = _resolve_member(query)
                content = member.mention if member else f"Couldn't find a Discord user matching {query!r} in this server."
            elif name == "send_channel_message":
                text = str(args.get("text") or "").strip()[:1900]
                if not text:
                    content = "No message text given."
                    failed = True
                else:
                    try:
                        await session.text_channel.send(text)
                        content = "Sent."
                    except discord.HTTPException as e:
                        content = f"Failed to send: {e}"
                        failed = True
            elif name == "fetch_url":
                url = str(args.get("url") or "").strip()
                if not url:
                    content = "No URL given."
                    failed = True
                else:
                    content = await _fetch_url_text(url)
            elif name == "get_user_notes":
                query = str(args.get("discord_user") or "").strip()
                member = _resolve_member(query)
                if member is None:
                    content = f"Couldn't find a Discord user matching {query!r} in this server."
                else:
                    with db_conn() as conn:
                        with conn.cursor() as cur:
                            notes = get_radio_user_notes(cur, str(member.id))
                    content = f"Notes on {member.display_name}: {notes}" if notes else f"No notes yet on {member.display_name}."
            elif name == "remember_user_note":
                query = str(args.get("discord_user") or "").strip()
                note = str(args.get("note") or "").strip()[:500]
                member = _resolve_member(query)
                if member is None:
                    content = f"Couldn't find a Discord user matching {query!r} in this server."
                    failed = True
                elif not note:
                    content = "No note text given."
                    failed = True
                else:
                    with db_conn() as conn:
                        with conn.cursor() as cur:
                            add_radio_user_note(cur, str(member.id), note)
                        conn.commit()
                    content = f"Noted about {member.display_name}: {note}"
            elif name == "report_inappropriate_request":
                reason = str(args.get("reason") or "")[:500]
                embed = discord.Embed(title="⚠️ Radio AI host flagged a request", color=0xED4245, timestamp=_now())
                if requester is not None:
                    embed.add_field(name="From", value=f"{requester.mention} ({requester} / {requester.id})", inline=False)
                embed.add_field(name="Request", value=(request_message or "(unknown)")[:1024], inline=False)
                embed.add_field(name="AI's reason", value=reason or "(none given)", inline=False)
                try:
                    await _mod_log(embed)
                    content = "Reported to the mod log."
                except Exception as e:
                    content = f"Failed to report: {e}"
                    failed = True
            elif name == "report_user_message":
                author = str(args.get("author") or "unknown")[:200]
                excerpt = str(args.get("excerpt") or "")[:1024]
                reason = str(args.get("reason") or "")[:500]
                embed = discord.Embed(title="⚠️ Radio AI host flagged a message", color=0xED4245, timestamp=_now())
                embed.add_field(name="Author (as shown in chat)", value=author, inline=False)
                embed.add_field(name="Content", value=excerpt or "(none given)", inline=False)
                embed.add_field(name="AI's reason", value=reason or "(none given)", inline=False)
                if not MESSAGE_REPORTS_CHANNEL_ID:
                    content = "Message reports channel isn't configured."
                    failed = True
                else:
                    try:
                        await _message_report_log(embed)
                        content = "Reported to the message-reports channel."
                    except Exception as e:
                        content = f"Failed to report: {e}"
                        failed = True
            elif name == "set_check_timer":
                prompt_text = str(args.get("prompt") or "").strip()
                try:
                    delay = float(args.get("delay_seconds"))
                except (TypeError, ValueError):
                    delay = None
                if not prompt_text or delay is None:
                    content = "Need both delay_seconds and prompt to set a timer."
                    failed = True
                else:
                    delay = max(45.0, min(120.0, delay))
                    session.timer_at = _time.monotonic() + delay
                    session.timer_prompt = prompt_text
                    content = f"Timer set for {int(delay)}s from now."
            elif name == "read_recent_chat":
                limit = args.get("limit")
                limit = max(1, min(50, int(limit))) if isinstance(limit, (int, float)) else 25
                chat_log, _images = await _recent_chat_log(session.text_channel, limit=limit)
                content = chat_log
            elif name == "describe_recent_images":
                content = await _describe_recent_images(session)
            elif name == "web_search":
                query = str(args.get("query") or "").strip()
                if not query:
                    content = "No search query given."
                    failed = True
                else:
                    snippets = await _web_search_snippets(query)
                    content = "\n".join(f"- {s}" for s in snippets) if snippets else "No results."
            elif name == "refresh_youtube_login":
                content = await _trigger_youtube_oauth_refresh()
            else:
                content = f"Unknown tool {name!r}."
                failed = True
        except Exception as e:
            content = f"Tool {name!r} failed: {e}"
            failed = True

        if failed:
            explanation = await _explain_tool_failure(name, args, content)
            try:
                embed = discord.Embed(title="⚠️ Radio AI host tool call failed", color=0xED4245, timestamp=_now())
                embed.add_field(name="Tool", value=str(name), inline=False)
                embed.add_field(name="Arguments", value=str(args)[:1024] or "(none)", inline=False)
                embed.add_field(name="Result", value=content[:1024], inline=False)
                embed.add_field(name="AI's explanation", value=explanation[:1024], inline=False)
                await _activity_log(embed)
            except Exception as e:
                print(f"[bot] radio: activity-log of tool failure failed: {e}", flush=True)

        results.append({"role": "tool", "tool_call_id": call.get("id", ""), "content": content})
    return results


async def _chat_with_tools(
    prompt: str, tools: list[dict], session: "_RadioSession",
    think: str | None = RADIO_THINK, timeout: float = 120.0, model: str = RADIO_MODEL,
    background: bool = False, images: list[str] | None = None, **tool_ctx,
) -> str:
    """Runs prompt through Ollama, executing any tool calls (status/rules/
    reports) and re-asking, up to 3 rounds, then returns the final text
    content. images, if given, rides along as vision input (OpenAI-style
    image_url content blocks) - only does anything for a model that
    actually supports vision (the configured remote Haiku model does;
    local Ollama models here don't and would just ignore/choke on it)."""
    if images:
        content = [{"type": "text", "text": prompt}] + [{"type": "image_url", "image_url": {"url": u}} for u in images]
    else:
        content = prompt
    messages = [{"role": "user", "content": content}]
    assistant_msg: dict = {}
    rounds = 25
    for i in range(rounds):
        # Force a plain-text answer on the last round (no tools offered) -
        # otherwise a model that keeps reaching for tools instead of ever
        # finalizing its reply burns every round on tool calls and we end up
        # returning its last empty tool-call message, which fails to parse
        # as a valid action/reply and gets treated as a planner failure.
        round_tools = tools if i < rounds - 1 else None
        assistant_msg = await _ollama_chat(messages, tools=round_tools, think=think, timeout=timeout, model=model, background=background)
        tool_calls = assistant_msg.get("tool_calls")
        if not tool_calls:
            return assistant_msg.get("content") or ""
        messages.append(assistant_msg)
        messages.extend(await _run_radio_tools(session, tool_calls, **tool_ctx))
    return assistant_msg.get("content") or ""


async def _fetch_url_text(url: str, limit: int = 2000) -> str:
    """Fetches a URL and returns its page title + extracted text, truncated -
    for reading a specific link someone shared (chat, embed), not general
    scraping. Caps how much is downloaded/returned and only reads text/HTML."""
    if not re.match(r"^https?://", url, re.IGNORECASE):
        return "Only http/https URLs are supported."
    try:
        async with ClientSession() as session:
            async with session.get(
                url,
                headers={"User-Agent": "Mozilla/5.0 (RevivetendoRadioBot)"},
                timeout=aiohttp.ClientTimeout(total=10),
                max_redirects=5,
            ) as resp:
                content_type = resp.headers.get("Content-Type", "")
                if "text/html" not in content_type and "text/plain" not in content_type:
                    return f"Can't read this - content type is {content_type or 'unknown'}, not a text/HTML page."
                raw = await resp.content.read(1_000_000)  # cap how much we download
    except asyncio.TimeoutError:
        return "Fetching that link timed out."
    except Exception as e:
        return f"Couldn't fetch that link: {e}"

    html = raw.decode("utf-8", errors="replace")
    soup = BeautifulSoup(html, "html.parser")
    for tag in soup(["script", "style"]):
        tag.decompose()
    title = soup.title.get_text(strip=True) if soup.title else ""
    text = re.sub(r"\s+", " ", soup.get_text(" ", strip=True))[:limit]
    return f"{title}\n{text}" if title else (text or "(empty page)")


async def _web_search_snippets(query: str, limit: int = 4) -> list[str]:
    """Scrapes DuckDuckGo's no-JS HTML results page - no search API/key is set up for this project."""
    async with ClientSession() as session:
        async with session.post(
            "https://html.duckduckgo.com/html/",
            data={"q": query},
            headers={"User-Agent": "Mozilla/5.0 (RevivetendoRadioBot)"},
            timeout=aiohttp.ClientTimeout(total=10),
        ) as resp:
            html = await resp.text()
    soup = BeautifulSoup(html, "html.parser")
    snippets = [el.get_text(" ", strip=True) for el in soup.select(".result__snippet")[:limit]]
    return [s for s in snippets if s]


_RADIO_MAX_IMAGES = 3  # cap how many images ride along per call - vision tokens add up fast


async def _recent_chat_log(channel: discord.abc.Messageable, limit: int = 25) -> tuple[str, list[str]]:
    """Builds the chat-log text the radio prompts see, plus the most recent
    image URLs (capped) to actually send as vision input to models that
    support it (the configured Haiku model does). Includes other bots'
    messages (just never this bot's own, to avoid feeding it back its own
    TALK/notify lines) tagged [user]/[bot] so the model knows which is
    which. Embeds still only get a textual description - only real image
    attachments/embed images are sent as vision input."""
    lines = []
    images: list[str] = []
    try:
        async for msg in channel.history(limit=limit):
            if msg.author.id == bot.user.id:
                continue
            content = msg.clean_content.strip()
            extras = []
            for att in msg.attachments:
                if att.content_type and att.content_type.startswith("image/"):
                    extras.append(f"[image: {att.url}]")
                    if len(images) < _RADIO_MAX_IMAGES:
                        images.append(att.url)
                elif att.filename:
                    extras.append(f"[attachment: {att.filename}]")
            for emb in msg.embeds:
                parts = [p for p in (emb.title, (emb.description or "")[:200]) if p]
                if parts:
                    extras.append(f"[embed: {' - '.join(parts)}]")
                if emb.image and emb.image.url:
                    extras.append(f"[image: {emb.image.url}]")
                    if len(images) < _RADIO_MAX_IMAGES:
                        images.append(emb.image.url)
            text = " ".join(([content] if content else []) + extras).strip()
            if not text:
                continue
            reply_tag = ""
            if msg.reference is not None:
                ref = msg.reference.resolved
                if ref is None:
                    try:
                        ref = await channel.fetch_message(msg.reference.message_id)
                    except (discord.NotFound, discord.HTTPException):
                        ref = None
                if isinstance(ref, discord.Message):
                    ref_text = ref.clean_content.strip().replace("\n", " ")[:80] or "(no text)"
                    reply_tag = f" (replying to {ref.author.display_name}: {ref_text})"
                else:
                    reply_tag = " (replying to a deleted/unknown message)"
            kind = "bot" if msg.author.bot else "user"
            stamp = msg.created_at.astimezone(timezone.utc).strftime("%H:%M:%S UTC")
            lines.append(f"[{stamp}] [{kind}] {msg.author.display_name}{reply_tag}: {text}")
    except discord.HTTPException:
        pass
    lines.reverse()
    images.reverse()
    return ("\n".join(lines) if lines else "(no recent messages)"), images[-_RADIO_MAX_IMAGES:]


async def _describe_recent_images(session: "_RadioSession") -> str:
    """Looks at any images in the recent chat via a separate one-shot vision
    call to the same remote Haiku model - split out from the main
    pick/interject calls so those stay text-only (no vision tokens) on
    every single turn; this only runs the vision pass when the host
    actually decides it wants to look, via the describe_recent_images
    tool."""
    chat_log, image_urls = await _recent_chat_log(session.text_channel)
    if not image_urls:
        return "No images in the recent chat."
    content = [
        {"type": "text", "text": (
            "Here's the recent text chat for context, followed by its images "
            "(oldest first) - briefly describe what's actually in each one, "
            "focusing on anything a radio host might want to react to or "
            f"mention:\n\n{chat_log}"
        )},
    ] + [{"type": "image_url", "image_url": {"url": u}} for u in image_urls]
    try:
        reply = await _ollama_chat(
            [{"role": "user", "content": content}], tools=None, think="low",
            timeout=_RADIO_BACKGROUND_TIMEOUT, model=RADIO_FOREGROUND_MODEL, background=True,
        )
    except Exception as e:
        return f"Couldn't look at the images: {e}"
    return (reply.get("content") or "").strip()[:1000] or "Nothing worth describing came back."


def _parse_radio_reply(reply: str):
    """Returns ("search", query) / ("song", song, reason) / ("talk", text), picking
    whichever label (SEARCH:/TALK:/SONG:) appears earliest, or None if unparseable."""
    best = None
    for label in ("SEARCH", "TALK", "SONG"):
        m = re.search(rf"^{label}:\s*(.+)", reply, re.IGNORECASE | re.MULTILINE)
        if m and (best is None or m.start() < best[0]):
            best = (m.start(), label, m)
    if best is None:
        return None
    _, label, m = best

    if label == "SEARCH":
        return ("search", m.group(1).strip().splitlines()[0].strip())

    if label == "TALK":
        text = m.group(1).strip()
        text = re.split(r"\n(?:SONG|SEARCH|REASON):", text, flags=re.IGNORECASE)[0].strip()
        return ("talk", text[:500])

    song = m.group(1).strip().splitlines()[0].strip()
    rm = re.search(r"^REASON:\s*(.+)", reply, re.IGNORECASE | re.MULTILINE)
    reason = rm.group(1).strip().splitlines()[0].strip() if rm else ""
    if reason.startswith("<") and reason.endswith(">"):
        # The model echoed the prompt's own placeholder instead of filling it in -
        # a weak-model failure mode (seen on the smaller background model) - treat as no reason.
        reason = ""
    return ("song", song, reason)


async def _decide_radio_action(
    session: "_RadioSession", history: list[str], request: str | None,
    research_notes: list[str] | None = None,
):
    """Returns an action tuple, or None if the background call timed out -
    which is routine on this box under load and handled silently (just skip
    this cycle), not announced as a break like a genuine Ollama outage is."""
    request_line = f'A listener asked for: "{request}"' if request else "No specific listener request right now - pick something fun."
    research = "; ".join(research_notes) if research_notes else "(none yet)"
    recent_actions = "; ".join(session.recent_actions[-15:]) if session.recent_actions else "(none yet)"
    live_status = await _fetch_voice_status(session.vc.channel, session)
    prompt = _RADIO_PICK_PROMPT.format(
        history=", ".join(history[-10:]) or "(none yet)", request_line=request_line, research=research,
        recent_actions=recent_actions, current_status=live_status or "(none set)", current_time=_current_time_line(),
    )

    break_reason = "the planner model's reply couldn't be parsed into a valid action"
    try:
        reply = await _chat_with_tools(prompt, _RADIO_PLANNER_TOOLS, session, think="low", timeout=_RADIO_BACKGROUND_TIMEOUT, model=RADIO_BACKGROUND_MODEL, background=True)
    except asyncio.TimeoutError:
        return None
    except Exception as e:
        print(f"[bot] radio: Rosaradia unreachable, taking a break: {e}", flush=True)
        reply = ""
        break_reason = f"the planner model was unreachable: {e}"

    parsed = _parse_radio_reply(reply)

    if parsed and parsed[0] == "search":
        query = parsed[1]
        try:
            snippets = await _web_search_snippets(query)
        except Exception as e:
            print(f"[bot] radio: web search failed: {e}", flush=True)
            snippets = []
        results_text = "\n".join(f"- {s}" for s in snippets) or "(no results)"
        try:
            reply = await _chat_with_tools(
                _RADIO_PICK_WITH_RESULTS_PROMPT.format(query=query, results=results_text),
                _RADIO_PLANNER_TOOLS, session, think="low", timeout=_RADIO_BACKGROUND_TIMEOUT, model=RADIO_BACKGROUND_MODEL, background=True,
            )
        except asyncio.TimeoutError:
            return None
        except Exception as e:
            print(f"[bot] radio: Rosaradia unreachable after search, taking a break: {e}", flush=True)
            reply = ""
            break_reason = f"the planner model was unreachable after a web search: {e}"
        parsed = _parse_radio_reply(reply)

    if parsed is None or parsed[0] == "search":
        if break_reason == "the planner model's reply couldn't be parsed into a valid action":
            print(f"[bot] radio: planner reply unparseable, raw text: {reply!r}", flush=True)
        return ("break", _RADIO_BREAK_SECONDS, break_reason)

    if parsed[0] == "song":
        # Tags whether this pick came from an actual listener ask (vs. an
        # autonomous pick) - _action_to_queue_item uses it to decide whether
        # the long-video cap below even applies.
        parsed = (*parsed, request is not None)

    return parsed


async def _play_and_wait(session: "_RadioSession", mixer: "_GuildMixer", source: discord.AudioSource, allow_reseek: bool = False) -> str:
    """Plays source through mixer and waits for it to end naturally, or for
    the session to be stopped/skipped (and reseeked, if allow_reseek).
    Returns whichever of 'done'/'stop'/'skip'/'reseek' ended the wait."""
    done = asyncio.Event()
    session.current_source = source
    mixer.add_source(_NotifyingSource(source, lambda: bot.loop.call_soon_threadsafe(done.set)))

    waiters = {
        asyncio.ensure_future(session.stop_event.wait()): "stop",
        asyncio.ensure_future(session.skip_event.wait()): "skip",
        asyncio.ensure_future(done.wait()): "done",
    }
    if allow_reseek:
        waiters[asyncio.ensure_future(session.reseek_event.wait())] = "reseek"

    finished, _pending = await asyncio.wait(waiters.keys(), return_when=asyncio.FIRST_COMPLETED)
    result = next(waiters[t] for t in finished)
    for t in waiters:
        if not t.done():
            t.cancel()

    if result == "skip":
        session.skip_event.clear()
    if result == "reseek":
        session.reseek_event.clear()
    session.current_source = None
    return result


_YOUTUBE_URL_RE = re.compile(
    r"^https?://(www\.|music\.|m\.)?(youtube\.com/(watch\?.*v=|shorts/|live/)|youtu\.be/)",
    re.IGNORECASE,
)

_YOUTUBE_DATA_API_KEY = os.environ.get("YOUTUBE_DATA_API_KEY")

_SONG_URL_CACHE_TTL = 14 * 86400  # seconds - shared Redis, so this survives restarts too
_SONG_URL_NO_MATCH = "\x00no-match\x00"  # sentinel stored for a confirmed no-match; Redis can't store None itself


def _song_cache_key(query: str) -> str:
    return "radio:song_url:" + re.sub(r"\s+", " ", query.strip().lower())


async def _resolve_song_url(query: str) -> str | None:
    """Turns a plain-text song request into a real YouTube watch URL via
    the official Data API v3 (a static API key, no session/cookie to go
    stale) - so it can go through _extract_youtube_audio's direct-link
    path (OAuth2, actually working) instead of yt-dlp's own ytsearch1,
    which hits the exact same WEB-client mismatch as the old direct-link
    bug but has no player_skip/player_client escape hatch at all. Returns
    the original query unchanged (letting _extract_youtube_audio fall back
    to a last-resort, no-auth ytsearch1 attempt - likely to fail too, but
    worth trying since this case is transient/no better option exists) if
    there's no key configured or the API call itself failed. Returns None
    (no fallback - nothing to retry with, and ytsearch1 would just hit the
    same broken path for no gain) if the Data API explicitly found no
    matching video for the query.

    A successful match or a confirmed no-match is cached in the shared
    Redis instance for 14 days (by normalized query text) so picking the
    same song again later - which happens a lot, the same artists/tracks
    keep coming up, and across restarts too - doesn't spend another
    search unit against the API's daily quota. A quota/API error isn't
    cached since it's transient and might succeed again shortly."""
    if _YOUTUBE_URL_RE.match(query.strip()):
        return query
    cache_key = _song_cache_key(query)
    cached = _cache_get(cache_key)
    if cached is not None:
        cached = cached.decode() if isinstance(cached, bytes) else cached
        return None if cached == _SONG_URL_NO_MATCH else cached
    if not _YOUTUBE_DATA_API_KEY:
        return query
    try:
        async with ClientSession() as session:
            async with session.get(
                "https://www.googleapis.com/youtube/v3/search",
                params={"part": "snippet", "type": "video", "maxResults": 1, "q": query, "key": _YOUTUBE_DATA_API_KEY},
                timeout=aiohttp.ClientTimeout(total=10),
            ) as resp:
                data = await resp.json()
        if "error" in data:
            print(f"[bot] radio: YouTube Data API error for {query!r}: {data['error'].get('message', data['error'])}", flush=True)
            return query
        items = data.get("items") or []
        video_id = items[0].get("id", {}).get("videoId") if items else None
        result = f"https://www.youtube.com/watch?v={video_id}" if video_id else None
        if result is None:
            print(f"[bot] radio: YouTube Data API found no results for {query!r}, skipping", flush=True)
        _cache_set(cache_key, result or _SONG_URL_NO_MATCH, _SONG_URL_CACHE_TTL)
        return result
    except Exception as e:
        print(f"[bot] radio: YouTube Data API search failed for {query!r}: {e}", flush=True)
        return query


def _extract_youtube_audio(query: str, display_name: str | None = None) -> dict:
    # A real YouTube link resolves directly instead of going through
    # ytsearch1, which would otherwise treat the URL itself as a search
    # string and could return something unrelated entirely.
    is_direct_link = bool(_YOUTUBE_URL_RE.match(query.strip()))
    target = query if is_direct_link else f"ytsearch1:{query}"
    with yt_dlp.YoutubeDL(_ytdl_opts(is_direct_link)) as ytdl:
        info = ytdl.extract_info(target, download=False)
    if "entries" in info:
        entries = [e for e in (info.get("entries") or []) if e]
        if not entries:
            raise RuntimeError(f"no YouTube results for {query!r}")
        info = entries[0]
    title = info.get("title")
    # The oauth2 player_skip workaround above never fetches anything that
    # would carry a real title - fix it up via oembed instead of settling
    # for yt-dlp's generic "<extractor> video #<id>" placeholder.
    if not title or title.startswith("youtube+oauth2 video #") or title == "youtube video":
        title = _oembed_title(info.get("webpage_url") or target) or title
    # googlevideo.com URLs are only served to requests carrying the same
    # headers (User-Agent above all) yt-dlp used to obtain them - ffmpeg
    # fetching the bare URL without them just hangs/retries forever with no
    # error, so the headers have to ride along with the stream URL.
    return {
        "title": title or display_name or query,
        "url": info["url"],
        "webpage_url": info.get("webpage_url", ""),
        "http_headers": dict(info.get("http_headers") or {}),
        "duration": info.get("duration"),
    }


def _ffmpeg_opts_with_offset(offset: float, http_headers: dict | None = None) -> dict:
    opts = dict(_YTDL_FFMPEG_OPTIONS)
    before = opts["before_options"]
    if http_headers:
        header_block = "".join(f"{k}: {v}\r\n" for k, v in http_headers.items())
        before = f"-headers {shlex.quote(header_block)} {before}"
    if offset > 0.01:
        before = f"-ss {offset:.2f} {before}"
    opts["before_options"] = before
    return opts


async def _play_song(session: "_RadioSession", mixer: "_GuildMixer", info: dict) -> str:
    """Plays info's stream, replaying at a new offset whenever the AI seeks
    within it (SEEK action). Returns 'done'/'skip' once it's time to move on,
    or 'stop' if the session ended while this song was playing."""
    session.current_song_title = info["title"]
    offset = 0.0
    try:
        while True:
            ffmpeg_opts = _ffmpeg_opts_with_offset(offset, info.get("http_headers"))
            source = _VolumeScaledSource(discord.FFmpegPCMAudio(info["url"], **ffmpeg_opts), session)
            session.current_song_started = _time.monotonic() - offset
            result = await _play_and_wait(session, mixer, source, allow_reseek=True)
            if result == "reseek":
                offset = session.pending_reseek_offset or 0.0
                session.pending_reseek_offset = None
                continue
            return result
    finally:
        session.current_song_title = None
        session.current_song_started = None


async def _set_voice_status(channel: discord.VoiceChannel, status: str | None, session: "_RadioSession | None" = None):
    """Sets the voice channel's status line (visible to everyone in the
    server, even outside the VC) - discord.py 2.7 has no high-level wrapper
    for this yet, so this calls the underlying HTTP route directly. Needs the
    'Set Voice Channel Status' permission; fails harmlessly without it."""
    text = status[:500] if status else None
    if session is not None:
        session.current_status = text
    try:
        await bot.http.edit_voice_channel_status(text, channel_id=channel.id)
    except discord.HTTPException as e:
        print(f"[bot] radio: couldn't set voice channel status: {e}", flush=True)


async def _fetch_voice_status(channel: discord.VoiceChannel, session: "_RadioSession | None" = None) -> str | None:
    """Fetches the voice channel's REAL current status line from Discord -
    discord.py has no cached attribute for this (nor an event for when it
    changes), so session.current_status is only ever updated when the bot
    itself sets it. Without this, the host would blindly overwrite a status
    a human edited in manually (extra info added, a mod note, etc) since
    its own cached idea of "current" would be stale. Keeps session in sync
    as a side effect so other reads of session.current_status stay
    accurate too. Falls back to the stale cache if the fetch fails."""
    try:
        data = await bot.http.get_channel(channel.id)
        status = data.get("status")
    except discord.HTTPException as e:
        print(f"[bot] radio: couldn't fetch voice channel status: {e}", flush=True)
        return session.current_status if session is not None else None
    if session is not None:
        session.current_status = status
    return status


async def _radio_say(session: "_RadioSession", mixer: "_GuildMixer", text: str):
    # Spoken via TTS below, not echoed to the text channel (use
    # send_channel_message for that) and not auto-pushed into the voice
    # channel status either - that's the model's own set_channel_status
    # tool's job, raw spoken text would bypass its length cap/shortcode
    # stripping and overwrite whatever it had deliberately set.
    try:
        embed = discord.Embed(title="Radio TTS (AI host)", color=0x5865F2, timestamp=_now())
        embed.add_field(name="Channel", value=session.vc.channel.mention)
        embed.add_field(name="Text", value=text, inline=False)
        await _tts_log(embed)
        # Also mirror to the activity log - moderators watching that channel
        # should see what the AI host is saying on air (song/vibe/reason
        # commentary) as context, without needing to also watch the TTS log.
        await _activity_log(embed)
    except Exception as e:
        print(f"[bot] radio: tts-log failed: {e}", flush=True)

    wav_path = await asyncio.to_thread(_synthesize_tts_wav, _strip_for_tts(text))
    try:
        source = _VolumeScaledSource(discord.FFmpegPCMAudio(wav_path), session)
        await _play_and_wait(session, mixer, source)
    finally:
        os.remove(wav_path)


async def _radio_interject(session: "_RadioSession", mixer: "_GuildMixer", text: str):
    """Talks OVER whatever's currently playing instead of stopping it -
    ducks the song's volume for the duration, for a news-flash/shoutout
    style interjection. Deliberately doesn't touch session.current_source/
    skip_event/stop_event, so it can't collide with the song's own
    _play_and_wait loop running concurrently."""
    try:
        embed = discord.Embed(title="Radio interjection (AI host, over music)", color=0x5865F2, timestamp=_now())
        embed.add_field(name="Channel", value=session.vc.channel.mention)
        embed.add_field(name="Text", value=text, inline=False)
        await _tts_log(embed)
        await _activity_log(embed)
    except Exception as e:
        print(f"[bot] radio: tts-log failed: {e}", flush=True)

    wav_path = await asyncio.to_thread(_synthesize_tts_wav, _strip_for_tts(text))
    session.ducking = True
    done = asyncio.Event()
    source = _VolumeScaledSource(discord.FFmpegPCMAudio(wav_path), session, duck=False)
    mixer.add_source(_NotifyingSource(source, lambda: bot.loop.call_soon_threadsafe(done.set)))
    try:
        await done.wait()
    finally:
        session.ducking = False
        os.remove(wav_path)


async def _radio_break(session: "_RadioSession", mixer: "_GuildMixer", seconds: float, reason: str = "(unknown)"):
    """Something's actually wrong on the backend (model unreachable, an
    unparseable reply) - this is an operational failure, not content for
    listeners, so it's reported to the activity log for moderators with the
    real reason, not announced out loud over TTS. Goes quiet (no fallback
    song) for `seconds`, then lets the loop try the planner again."""
    try:
        embed = discord.Embed(title="⚠️ Radio AI host taking a break (planner failure)", color=0xED4245, timestamp=_now())
        embed.add_field(name="Channel", value=session.vc.channel.mention)
        embed.add_field(name="Reason", value=reason[:1024], inline=False)
        embed.add_field(name="Break duration", value=f"{seconds:.0f}s", inline=False)
        await _activity_log(embed)
    except Exception as e:
        print(f"[bot] radio: activity-log of break failed: {e}", flush=True)

    await _set_voice_status(session.vc.channel, "⏸️ On a short break", session)

    stop_wait = asyncio.ensure_future(session.stop_event.wait())
    sleep_wait = asyncio.ensure_future(asyncio.sleep(seconds))
    try:
        await asyncio.wait({stop_wait, sleep_wait}, return_when=asyncio.FIRST_COMPLETED)
    finally:
        for t in (stop_wait, sleep_wait):
            if not t.done():
                t.cancel()


_RADIO_QUEUE_TARGET = 2  # how many items the planner tries to keep pre-built ahead of playback
_RADIO_RESEARCH_INTERVAL = 300.0  # seconds between idle background web-research refreshes
_RADIO_RESEARCH_TOPICS = [
    "Nintendo video game soundtracks",
    "chiptune and video game remixes",
    "retro gaming news",
    "classic Mario and Zelda music",
]


async def _action_to_queue_item(action) -> dict | None:
    """Turns a _decide_radio_action() result into a ready-to-play queue item -
    for songs, this does the yt-dlp lookup now (the slow, network-bound part)
    so playback never has to wait on it later."""
    if action[0] == "talk":
        return {"kind": "talk", "text": action[1]}

    if action[0] == "break":
        return {"kind": "break", "seconds": action[1], "reason": action[2] if len(action) > 2 else "(unknown)"}

    _, song, reason, *rest = action
    explicit_request = rest[0] if rest else False
    resolved_song = await _resolve_song_url(song)
    if resolved_song is None:
        return None
    try:
        info = await asyncio.to_thread(_extract_youtube_audio, resolved_song, song)
    except Exception as e:
        print(f"[bot] radio: yt-dlp lookup failed for {song!r}: {e}", flush=True)
        return None
    duration = info.get("duration")
    if duration and duration > _RADIO_MAX_AUTO_DURATION and not explicit_request:
        print(f"[bot] radio: skipping {song!r} - {int(duration)}s is over the {_RADIO_MAX_AUTO_DURATION}s cap for an unprompted pick", flush=True)
        return None
    return {"kind": "song", "info": info, "reason": reason}


async def _refresh_radio_research(session: "_RadioSession"):
    """Background web research the picker can loosely draw on - run on an
    idle timer, not on the playback-blocking path."""
    topic = random.choice(_RADIO_RESEARCH_TOPICS)
    try:
        snippets = await _web_search_snippets(f"{topic} trending")
    except Exception as e:
        print(f"[bot] radio: background research failed: {e}", flush=True)
        return
    if snippets:
        session.research_notes = snippets[:4]


_RADIO_INTERJECT_INTERVAL = 90.0  # don't even consider interjecting more often than this
_RADIO_INTERJECT_PROMPT = """You are Rosaradia, hosting "Revivetendo Radio" live. A song is currently playing. You can optionally break in over the music for a few seconds with a quick news flash, shoutout, or update - like a real radio host - without stopping the song.

Worth actively checking get_voice_channel_members every so often even without a specific reason to - it tells you who's listening and what they're currently up to (a game, Spotify, a custom status), which can itself be worth a shoutout. If you spot someone who wasn't there last time you checked, a quick "hey, welcome in" introducing yourself as Rosaradia is a nice touch - don't force it every time though.

Call read_recent_chat for what's currently being talked about - react to a real topic there rather than only ever interjecting about the song/research notes.

Background research notes you can draw on: {research}

Your own last few actions, most recent last (for continuity - don't just repeat what you just did): {recent_actions}

Current time: {current_time}
Current voice channel status line: {current_status}

Most of the time there's nothing worth interrupting the music for - silence is the right call far more often than not. Reply with EXACTLY ONE of:

INTERJECT: <1 short sentence, spoken style - a quick update/shoutout/news flash - plain speech only, no emoji/markdown, it gets read aloud by TTS>
SKIP: nothing worth saying right now

If you do interject, don't reuse a sentence (or near-identical one) you've said before - make it specific to what's actually happening right now.
"""


async def _maybe_interject(session: "_RadioSession", mixer: "_GuildMixer"):
    """Occasionally, while a song is playing, asks the model if it wants to
    break in with a quick update - purely optional, SKIP is the common
    case. Runs on the planner's idle timer, same spirit as research
    refreshes, so it never competes with queue-building for Ollama time."""
    if session.current_song_title is None or session.ducking:
        return
    research = "; ".join(session.research_notes) if session.research_notes else "(none yet)"
    recent_actions = "; ".join(session.recent_actions[-15:]) if session.recent_actions else "(none yet)"
    live_status = await _fetch_voice_status(session.vc.channel, session)
    prompt = _RADIO_INTERJECT_PROMPT.format(
        research=research, recent_actions=recent_actions, current_status=live_status or "(none set)", current_time=_current_time_line(),
    )
    try:
        reply = await _chat_with_tools(prompt, _RADIO_BASE_TOOLS, session, think="low", timeout=_RADIO_BACKGROUND_TIMEOUT, model=RADIO_BACKGROUND_MODEL, background=True)
    except asyncio.TimeoutError:
        return
    except Exception as e:
        print(f"[bot] radio: interject check failed: {e}", flush=True)
        return
    m = re.search(r"^INTERJECT:\s*(.+)", reply, re.IGNORECASE | re.MULTILINE)
    if m and session.current_song_title is not None and not session.ducking:
        await _radio_interject(session, mixer, m.group(1).strip().splitlines()[0].strip()[:300])


async def _radio_planner_loop(session: "_RadioSession", mixer: "_GuildMixer"):
    """Runs concurrently with _radio_loop: keeps session.upcoming topped up a
    couple items ahead so playback never stalls on an Ollama/yt-dlp
    round-trip, prioritizes a fresh listener request by building it next and
    jumping it to the front of the queue, and refreshes background research
    on an idle timer. Cancelled by _radio_loop when the session stops."""
    last_research = 0.0
    last_interject = 0.0
    try:
        while True:
            if _time.monotonic() < session.quiet_until:
                # Rosaradia was unreachable recently; don't hammer it every cycle -
                # just wait out the break that's already queued/playing.
                await asyncio.sleep(2)
                continue

            if session.timer_at and _time.monotonic() >= session.timer_at:
                timer_prompt = session.timer_prompt
                session.timer_at = 0.0
                session.timer_prompt = ""
                asyncio.ensure_future(_handle_live_request(session, timer_prompt, self_triggered=True))
                continue

            request = session.pending_request
            if request:
                session.pending_request = None
                try:
                    action = await _decide_radio_action(session, session.history, request, session.research_notes)
                except Exception as e:
                    print(f"[bot] radio: planner decide (request) failed: {e}", flush=True)
                    await asyncio.sleep(3)
                    continue
                if action is None:  # timed out - silent, retry next cycle
                    session.pending_request = request  # don't drop the request
                    continue
                item = await _action_to_queue_item(action)
                if item:
                    if item["kind"] == "break":
                        session.quiet_until = _time.monotonic() + item["seconds"]
                    session.upcoming.insert(0, item)  # requests jump the queue
                elif action[0] == "song":
                    # yt-dlp lookup failed - remember it as "already tried" so the
                    # model doesn't just re-pick the same unplayable song forever.
                    session.history.append(action[1])
                    session.history = session.history[-20:]
                continue

            if len(session.upcoming) >= _RADIO_QUEUE_TARGET:
                now = _time.monotonic()
                if now - last_research > _RADIO_RESEARCH_INTERVAL:
                    last_research = now
                    await _refresh_radio_research(session)
                elif now - last_interject > _RADIO_INTERJECT_INTERVAL:
                    last_interject = now
                    await _maybe_interject(session, mixer)
                else:
                    await asyncio.sleep(2)
                continue

            queued_titles = session.history + [i["info"]["title"] for i in session.upcoming if i["kind"] == "song"]
            try:
                action = await _decide_radio_action(session, queued_titles, None, session.research_notes)
            except Exception as e:
                print(f"[bot] radio: planner decide failed: {e}", flush=True)
                await asyncio.sleep(5)
                continue
            if action is None:  # timed out - silent, just try again next cycle
                continue
            item = await _action_to_queue_item(action)
            if item:
                if item["kind"] == "break":
                    session.quiet_until = _time.monotonic() + item["seconds"]
                session.upcoming.append(item)
            elif action[0] == "song":
                # yt-dlp lookup failed - remember it as "already tried" so the
                # model doesn't just re-pick the same unplayable song forever.
                session.history.append(action[1])
                session.history = session.history[-20:]
    except asyncio.CancelledError:
        pass


async def _next_queued_item(session: "_RadioSession") -> dict | None:
    """Waits for the planner to have something ready, or for the session to
    stop. Returns None only if the session stopped first."""
    while not session.stop_event.is_set():
        if session.upcoming:
            return session.upcoming.pop(0)
        await asyncio.sleep(0.25)
    return None


async def _radio_loop(session: "_RadioSession", guild_id: int):
    mixer = _get_or_create_mixer(session.vc)
    session.planner_task = asyncio.ensure_future(_radio_planner_loop(session, mixer))
    try:
        while not session.stop_event.is_set():
            item = await _next_queued_item(session)
            if item is None:
                break

            if item["kind"] == "talk":
                await _radio_say(session, mixer, item["text"])
                session.record_action(f"Talked: {item['text']}")
                continue

            if item["kind"] == "break":
                await _radio_break(session, mixer, item["seconds"], item.get("reason", "(unknown)"))
                session.record_action(f"Took a break ({item['seconds']:.0f}s) - {item.get('reason', '(unknown)')}")
                continue

            info = item["info"]
            reason = item.get("reason", "")
            session.history.append(info["title"])
            session.history = session.history[-20:]
            session.record_action(f"Played: {info['title']}" + (f" (reason: {reason})" if reason else ""))

            try:
                await session.text_channel.send(
                    f"▶️ Now playing **{info['title']}**"
                    + (f"\n{info['webpage_url']}" if info["webpage_url"] else "")
                )
            except discord.HTTPException:
                pass
            await _set_voice_status(session.vc.channel, f"🎵 {info['title']}", session)
            try:
                embed = discord.Embed(title="🎵 Radio AI host playing a song", color=0x5865F2, timestamp=_now())
                embed.add_field(name="Channel", value=session.vc.channel.mention)
                embed.add_field(name="Song", value=info["title"], inline=False)
                if reason:
                    embed.add_field(name="AI's reason", value=reason, inline=False)
                await _activity_log(embed)
            except Exception as e:
                print(f"[bot] radio: activity-log of song play failed: {e}", flush=True)

            # The AI's pick reason isn't posted as text - it says it out loud instead,
            # like a real DJ introducing the track, rather than printing a "why" caption.
            if reason:
                await _radio_say(session, mixer, reason)

            await _play_song(session, mixer, info)
    finally:
        session.planner_task.cancel()
        try:
            await session.planner_task
        except (asyncio.CancelledError, Exception):
            pass
        _radio_sessions.pop(guild_id, None)
        await _set_voice_status(session.vc.channel, None, session)
        # Stopping the radio no longer drops the voice connection - the bot
        # joined on its own account (not for this radio session specifically),
        # so it stays connected until something else (/leavevc etc.) leaves.


_RADIO_LIVE_ACTION_PROMPT = """You are Rosaradia, hosting "Revivetendo Radio" live in a Discord voice channel. {trigger_line}

Current state: {current}
Current volume: {volume}%

Your own last few actions, most recent last (for continuity - don't just repeat what you just did): {recent_actions}

Current time: {current_time}
Current voice channel status line: {current_status}

You also have set_channel_status/get_channel_status tools for the voice channel's visible status line (seen by the whole server, not just listeners in the VC) - call set_channel_status if the message is about the vibe/mood/what's showing, or if you just want to reflect something fun; it has to actually describe something different from the current one above, not repeat it. get_voice_channel_members is worth checking too, not just for names but for what people are currently up to (a game, Spotify, a custom status) - real context for the vibe. You also have get_user_notes/remember_user_note to recall or save things about {requester_name} (music taste, preferences, past requests) - use that exact name, it's their real Discord name. Whatever you noted about them before doesn't come back to mind on its own - actually call get_user_notes on {requester_name} before reacting, it's cheap and it's how a real personalized reaction happens instead of a generic one; save a note back if they just told you something worth remembering. If this request itself is inappropriate (harassment, slurs, asking you to say something hateful, etc - check get_server_rules if unsure), use report_inappropriate_request instead of acting on it.

Decide your IMMEDIATE on-air reaction - this happens right now, not whenever the current song ends. Reply with EXACTLY ONE of:

SKIP: <short reason>                  (stop the current song right now and move on - e.g. "skip this", "play something else", a strong new request)
SEEK: <seconds, may be negative>       (jump forward/back within the CURRENT song - only makes sense if a song is playing; e.g. +30 or -15)
VOLUME: <0-200>                        (set the playback volume to this percent right now)
TALK: <1-2 sentences, spoken style, plain speech only, no emoji/markdown, it gets read aloud by TTS>    (react out loud without changing playback - e.g. acknowledging a request, chatting back)
QUEUE: <short note>                    (do nothing right now - just take this into account when picking the next song)

Nothing else confirms this request was received - the slash command itself only gets a bare checkmark. If it's worth acknowledging in text (e.g. confirming you'll queue it), use send_channel_message yourself.

Pick whichever best fits the message. When unsure, prefer QUEUE.

Don't fall back on the same canned phrase you've used for other requests - react to what THIS specific message actually says (quote or paraphrase it), even when the action you end up picking is the same one as last time.
"""


def _parse_live_action(reply: str):
    """Returns ("skip", reason) / ("seek", seconds) / ("volume", pct) /
    ("talk", text) / ("queue", note), or None if unparseable."""
    best = None
    for label in ("SKIP", "SEEK", "VOLUME", "TALK", "QUEUE"):
        m = re.search(rf"^{label}:\s*(.+)", reply, re.IGNORECASE | re.MULTILINE)
        if m and (best is None or m.start() < best[0]):
            best = (m.start(), label, m)
    if best is None:
        return None
    _, label, m = best
    value = m.group(1).strip().splitlines()[0].strip()

    if label == "SKIP":
        return ("skip", value)
    if label == "SEEK":
        num = re.search(r"-?\d+(?:\.\d+)?", value)
        return ("seek", float(num.group()) if num else 0.0)
    if label == "VOLUME":
        num = re.search(r"\d+(?:\.\d+)?", value)
        pct = float(num.group()) if num else 100.0
        return ("volume", max(0.0, min(200.0, pct)))
    if label == "TALK":
        return ("talk", value[:500])
    return ("queue", value)


async def _radio_notify(session: "_RadioSession", text: str):
    try:
        await session.text_channel.send(text)
    except discord.HTTPException:
        pass


async def _handle_live_request(
    session: "_RadioSession", message: str, requester: "discord.abc.User | None" = None, self_triggered: bool = False,
):
    """Reacts to a /revivetendo_radio message:<...> request immediately and
    concurrently with whatever the main loop/planner are doing - the AI can
    skip/seek/change volume/talk right away instead of only being considered
    whenever the planner next builds a queue item. self_triggered=True is
    used for a set_check_timer firing instead of a real listener message -
    same reaction flow, just worded differently since there's no requester."""
    if session.current_song_title and session.current_song_started is not None:
        elapsed = max(0.0, _time.monotonic() - session.current_song_started)
        current = f'"{session.current_song_title}" is playing ({int(elapsed)}s in)'
    else:
        current = "nothing is playing right now (between songs or mid-announcement)"

    recent_actions = "; ".join(session.recent_actions[-15:]) if session.recent_actions else "(none yet)"
    live_status = await _fetch_voice_status(session.vc.channel, session)
    if self_triggered:
        requester_name = "whoever's around"
        trigger_line = f'A check-in timer you set earlier just fired with this reminder to yourself: "{message}"'
    else:
        requester_name = requester.display_name if requester is not None else "A listener"
        trigger_line = f'{requester_name} just sent this message: "{message}"'
    prompt = _RADIO_LIVE_ACTION_PROMPT.format(
        message=message, current=current, volume=int(session.volume * 100),
        recent_actions=recent_actions, current_status=live_status or "(none set)", current_time=_current_time_line(),
        requester_name=requester_name, trigger_line=trigger_line,
    )

    try:
        reply = await _chat_with_tools(
            prompt, _RADIO_LIVE_TOOLS, session, think="low", timeout=_RADIO_FOREGROUND_TIMEOUT, model=RADIO_FOREGROUND_MODEL,
            requester=requester, request_message=message,
        )
    except Exception as e:
        print(f"[bot] radio: live request failed, queueing instead: {e}", flush=True)
        session.request(message)
        return

    action = _parse_live_action(reply)
    if action is None:
        session.request(message)
        return

    kind = action[0]
    if kind == "skip":
        if session.skip():
            await _radio_notify(session, f"⏭️ Skipping — {action[1] or 'got a request'}.")
        session.request(message)
        session.record_action(f"Skipped (reason: {action[1] or 'listener request'})")
    elif kind == "seek":
        delta = action[1]
        if session.seek(delta):
            await _radio_notify(session, f"⏩ Jumping {'forward' if delta >= 0 else 'back'} {abs(int(delta))}s.")
            session.record_action(f"Seeked {'forward' if delta >= 0 else 'back'} {abs(int(delta))}s")
        else:
            session.request(message)
    elif kind == "volume":
        pct = action[1]
        session.set_volume(pct)
        await _radio_notify(session, f"🔊 Volume set to {int(pct)}%.")
        session.record_action(f"Set volume to {int(pct)}%")
    elif kind == "talk":
        mixer = _get_or_create_mixer(session.vc)
        if session.current_song_title is not None:
            await _radio_interject(session, mixer, action[1])  # talk over the song instead of stopping it
        else:
            await _radio_say(session, mixer, action[1])
        session.record_action(f"Talked: {action[1]}")
    else:
        session.request(message)
        session.record_action(f"Queued a note for later: {action[1]}")


@bot.tree.command(guild=_guild, name="revivetendo_radio", description="Turn the AI-hosted radio on/off, or (while it's running) send it a song request")
@app_commands.describe(
    state="Omit this to just send a request/message to an already-running radio; pass on/off to start or stop it",
    message="Request a song, suggest a topic/vibe, or just say hi to the AI host — requires the radio to already be on if you omit state",
)
@app_commands.choices(state=[
    app_commands.Choice(name="on", value="on"),
    app_commands.Choice(name="off", value="off"),
])
async def revivetendo_radio(
    interaction: discord.Interaction,
    state: app_commands.Choice[str] | None = None,
    message: app_commands.Range[str, 1, 300] | None = None,
):
    guild_id = interaction.guild_id

    if state is None:
        if not message:
            await interaction.response.send_message("❌ Pass `message:` to send a request, or `state:on`/`state:off` to start or stop the radio.", ephemeral=True)
            return
        session = _radio_sessions.get(guild_id)
        if session is None:
            await interaction.response.send_message("❌ Radio isn't running in this server — use `/revivetendo_radio state:on` first.", ephemeral=True)
            return
        await interaction.response.send_message("✅")
        asyncio.ensure_future(_handle_live_request(session, message, interaction.user))
        return

    if state.value == "off":
        session = _radio_sessions.get(guild_id)
        if session is None:
            await interaction.response.send_message("❌ Radio isn't running in this server right now.", ephemeral=True)
            return
        session.stop()
        await interaction.response.send_message("📻 Turning the radio off.")
        return

    existing = _radio_sessions.get(guild_id)
    if existing is not None:
        if message:
            await interaction.response.send_message("✅")
            asyncio.ensure_future(_handle_live_request(existing, message, interaction.user))
        else:
            await interaction.response.send_message("📻 Radio's already on in this server.", ephemeral=True)
        return

    if guild_id not in _active_voice_sessions:
        await interaction.response.send_message(
            "❌ The bot isn't connected to a voice channel here yet — join it with `/joinvc` first, then run this again.",
            ephemeral=True,
        )
        return

    vc = interaction.guild.voice_client
    if vc is None:
        await interaction.response.send_message("❌ Lost the voice connection — try `/joinvc` again.", ephemeral=True)
        return

    channel = vc.channel
    await interaction.response.send_message(
        f"📻 Starting **Revivetendo Radio** in **{channel.name}** — an AI host picking songs from YouTube, with "
        f"a chance to jump on the mic to talk. Use `/revivetendo_radio state:off` to stop, or `/revivetendo_radio message:<...>` "
        f"any time to send it a request."
        + (f"\n🎶 First request: \"{message}\"" if message else "")
    )

    await _set_voice_status(channel, "📻 Revivetendo Radio — starting...")

    session = _RadioSession(vc, interaction.channel)
    if message:
        session.request(message)
    _radio_sessions[guild_id] = session
    session.task = asyncio.ensure_future(_radio_loop(session, guild_id))
    _radio_start_events.setdefault(guild_id, asyncio.Event()).set()


@bot.tree.command(guild=_guild, name="whois", description="Look up the linked PNID for a Discord user")
@app_commands.describe(user="The Discord user to look up")
@is_moderator()
async def whois(interaction: discord.Interaction, user: discord.Member):
    with db_conn() as conn:
        with conn.cursor() as cur:
            pnid = linked_pnid(cur, str(user.id))
    if pnid:
        await interaction.response.send_message(f"🎮 {user.mention} → PNID **{pnid}**", ephemeral=True)
    else:
        await interaction.response.send_message(f"❓ {user.mention} has no linked PNID.", ephemeral=True)

# ──────────────────────────────────────────────
# Slash commands — moderation
# ──────────────────────────────────────────────

@bot.tree.context_menu(name="Report Message", guild=_guild)
async def report_message(interaction: discord.Interaction, message: discord.Message):
    content = message.content or "*(no text content)*"
    if len(content) > 1024:
        content = content[:1021] + "..."
    embed = discord.Embed(title="Message Reported", color=0xED4245, timestamp=_now())
    embed.add_field(name="Reported by", value=f"{interaction.user.mention} ({interaction.user} / {interaction.user.id})", inline=False)
    embed.add_field(name="Author",      value=f"{message.author.mention} ({message.author} / {message.author.id})", inline=False)
    embed.add_field(name="Channel",     value=f"{message.channel.mention} — [jump]({message.jump_url})", inline=False)
    embed.add_field(name="Content",     value=content, inline=False)
    if message.attachments:
        embed.add_field(name="Attachments", value="\n".join(a.url for a in message.attachments), inline=False)

    if not MESSAGE_REPORTS_CHANNEL_ID:
        await interaction.response.send_message("❌ Message reports channel isn't configured.", ephemeral=True)
        return
    try:
        await _message_report_log(embed)
    except discord.HTTPException as e:
        print(f"[bot] report_message: report log failed: {e}", flush=True)
        await interaction.response.send_message("❌ Failed to send report.", ephemeral=True)
        return
    await interaction.response.send_message("✅ Thanks, this message has been reported to the moderators.", ephemeral=True)

@bot.tree.command(guild=_guild, name="ban", description="Ban a member from the server")
@app_commands.describe(user="Member to ban", reason="Reason for the ban", delete_days="Days of messages to delete (0–7)")
@is_moderator()
async def ban_cmd(interaction: discord.Interaction, user: discord.Member, reason: str = "No reason provided", delete_days: int = 0):
    try:
        await user.send(f"🔨 You have been **banned** from **{interaction.guild.name}**.\nReason: {reason}")
    except discord.Forbidden:
        pass
    await user.ban(reason=f"{interaction.user}: {reason}", delete_message_days=max(0, min(7, delete_days)))
    embed = discord.Embed(title="Member Banned", color=0xED4245, timestamp=_now())
    embed.add_field(name="User",      value=f"{user} ({user.id})")
    embed.add_field(name="Moderator", value=str(interaction.user))
    embed.add_field(name="Reason",    value=reason, inline=False)
    await _mod_log(embed)
    await interaction.response.send_message(f"🔨 Banned **{user}**.", ephemeral=True)


@bot.tree.command(guild=_guild, name="kick", description="Kick a member from the server")
@app_commands.describe(user="Member to kick", reason="Reason for the kick")
@is_moderator()
async def kick_cmd(interaction: discord.Interaction, user: discord.Member, reason: str = "No reason provided"):
    try:
        await user.send(f"👢 You have been **kicked** from **{interaction.guild.name}**.\nReason: {reason}")
    except discord.Forbidden:
        pass
    await user.kick(reason=f"{interaction.user}: {reason}")
    embed = discord.Embed(title="Member Kicked", color=0xE67E22, timestamp=_now())
    embed.add_field(name="User",      value=f"{user} ({user.id})")
    embed.add_field(name="Moderator", value=str(interaction.user))
    embed.add_field(name="Reason",    value=reason, inline=False)
    await _mod_log(embed)
    await interaction.response.send_message(f"👢 Kicked **{user}**.", ephemeral=True)


@bot.tree.command(guild=_guild, name="timeout", description="Time out a member")
@app_commands.describe(user="Member to time out", minutes="Duration in minutes (max 40320 = 28 days)", reason="Reason")
@is_moderator()
async def timeout_cmd(interaction: discord.Interaction, user: discord.Member, minutes: int, reason: str = "No reason provided"):
    until = _now() + timedelta(minutes=max(1, min(40320, minutes)))
    await user.timeout(until, reason=f"{interaction.user}: {reason}")
    embed = discord.Embed(title="Member Timed Out", color=0xFEE75C, timestamp=_now())
    embed.add_field(name="User",      value=f"{user} ({user.id})")
    embed.add_field(name="Moderator", value=str(interaction.user))
    embed.add_field(name="Duration",  value=f"{minutes} minute(s)")
    embed.add_field(name="Reason",    value=reason, inline=False)
    await _mod_log(embed)
    await interaction.response.send_message(f"⏱️ Timed out **{user}** for {minutes} minute(s).", ephemeral=True)


@bot.tree.command(guild=_guild, name="warn", description="Issue a warning to a member")
@app_commands.describe(user="Member to warn", reason="Reason for the warning")
@is_moderator()
async def warn_cmd(interaction: discord.Interaction, user: discord.Member, reason: str):
    with db_conn() as conn:
        with conn.cursor() as cur:
            cur.execute(
                "INSERT INTO discord_warns (discord_id, moderator_id, reason) VALUES (%s, %s, %s)",
                (str(user.id), str(interaction.user.id), reason),
            )
            cur.execute("SELECT COUNT(*) FROM discord_warns WHERE discord_id = %s", (str(user.id),))
            total = cur.fetchone()[0]
        conn.commit()
    warn_msg = f"⚠️ You received a **warning** in **{interaction.guild.name}** (#{total} total).\nReason: {reason}"
    try:
        await user.send(warn_msg)
    except (discord.Forbidden, aiohttp.ClientPayloadError):
        if RING_FALLBACK_CH_ID and (ch := bot.get_channel(RING_FALLBACK_CH_ID)):
            await ch.send(f"{user.mention} {warn_msg}")
    embed = discord.Embed(title=f"Member Warned (#{total} total)", color=0xFEE75C, timestamp=_now())
    embed.add_field(name="User",      value=f"{user} ({user.id})")
    embed.add_field(name="Moderator", value=str(interaction.user))
    embed.add_field(name="Reason",    value=reason, inline=False)
    await _mod_log(embed)
    await interaction.response.send_message(f"⚠️ Warned **{user}** (warning #{total}).", ephemeral=True)


@bot.tree.command(guild=_guild, name="warns", description="List warnings for a member")
@app_commands.describe(user="Member to check")
@is_moderator()
async def warns_cmd(interaction: discord.Interaction, user: discord.Member):
    with db_conn() as conn:
        with conn.cursor() as cur:
            cur.execute(
                "SELECT reason, created_at FROM discord_warns WHERE discord_id = %s ORDER BY created_at DESC LIMIT 10",
                (str(user.id),),
            )
            rows = cur.fetchall()
    if not rows:
        await interaction.response.send_message(f"✅ {user.mention} has no warnings.", ephemeral=True)
        return
    embed = discord.Embed(title=f"Warnings for {user}", color=0xFEE75C, timestamp=_now())
    for reason, created_at in rows:
        embed.add_field(name=discord.utils.format_dt(created_at, "f"), value=reason, inline=False)
    await interaction.response.send_message(embed=embed, ephemeral=True)


@bot.tree.command(guild=_guild, name="clear", description="Delete recent messages in this channel")
@app_commands.describe(count="Number of messages to delete (1–100)")
@is_moderator()
async def clear_cmd(interaction: discord.Interaction, count: int):
    count = max(1, min(100, count))
    await interaction.response.defer(ephemeral=True)
    deleted = await interaction.channel.purge(limit=count)
    await interaction.followup.send(f"🗑️ Deleted {len(deleted)} message(s).", ephemeral=True)

# ──────────────────────────────────────────────
# Ring notification HTTP endpoint (called by friends-nex)
# ──────────────────────────────────────────────

async def _handle_ring(request):
    try:
        data = await request.json()
        target_pid = str(data.get("target_pid", ""))
        caller_pid = str(data.get("caller_pid", ""))

        with db_conn() as conn:
            with conn.cursor() as cur:
                cur.execute("""
                    SELECT wd.discord_id,
                           COALESCE(
                               NULLIF(pf.friend_nnid,''),
                               NULLIF(us2.nnid,''),
                               na2.username
                           )
                    FROM user_settings us
                    JOIN wii_devices wd ON wd.username = us.nnid
                    LEFT JOIN nex_accounts na2 ON na2.pid = %s
                    LEFT JOIN user_settings us2 ON us2.pid = %s
                    LEFT JOIN pretendo_friends pf ON pf.owner_pid = us.pid AND pf.friend_pid = %s
                    WHERE us.pid = %s AND wd.discord_id IS NOT NULL
                """, (caller_pid, caller_pid, caller_pid, target_pid))
                row = cur.fetchone()

        if not row:
            return web.Response(text="no discord link")

        discord_id, caller_pnid = int(row[0]), row[1] or f"PID {caller_pid}"
        msg = (
            f"📞 **{caller_pnid}** is calling you on **WiiU Chat** via Revivetendo!\n"
            "Open the WiiU Chat app on your Wii U to answer."
        )
        user = await bot.fetch_user(discord_id)
        try:
            await user.send(msg)
            print(f"[bot] ring DM sent: caller={caller_pnid} → discord_id={discord_id}", flush=True)
        except (discord.Forbidden, aiohttp.ClientPayloadError):
            if RING_FALLBACK_CH_ID and (ch := bot.get_channel(RING_FALLBACK_CH_ID)):
                await ch.send(f"<@{discord_id}> {msg}")
                print(f"[bot] ring fallback channel: caller={caller_pnid} → discord_id={discord_id}", flush=True)
            else:
                print(f"[bot] ring DM blocked and no fallback channel configured for discord_id={discord_id}", flush=True)
        return web.Response(text="ok")
    except Exception as e:
        import traceback
        print(f"[bot] ring handler error: {e}\n{traceback.format_exc()}", flush=True)
        return web.Response(text=str(e), status=500)


async def _start_http():
    app = web.Application()
    app.router.add_post("/ring", _handle_ring)
    runner = web.AppRunner(app)
    await runner.setup()
    site = web.TCPSite(runner, "127.0.0.1", RING_PORT)
    await site.start()
    print(f"[bot] ring HTTP on 127.0.0.1:{RING_PORT}", flush=True)

# ──────────────────────────────────────────────
# Entry point
# ──────────────────────────────────────────────

async def main():
    db_init()
    async with bot:
        await _start_http()
        await bot.start(TOKEN)

asyncio.run(main())
