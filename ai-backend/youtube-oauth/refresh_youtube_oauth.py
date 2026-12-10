#!/usr/bin/env python3
"""Standalone service: keeps /revivetendo_radio's YouTube OAuth2 login
(via the yt-dlp-youtube-oauth2 plugin) valid, so bot.py's own yt-dlp
lookups never risk blocking on the interactive device-code flow
themselves - that flow needs a human to actually visit a URL and type a
code, which can't happen inline inside a song pick.

yt-dlp's oauth2 plugin caches its token (access + refresh) in yt-dlp's own
cache dir (shared by every yt_dlp.YoutubeDL instance on this machine,
bot.py's included, as long as none of them override cache_dir). This
service is the only thing that ever calls the plugin's login path - it
periodically re-validates/refreshes the cached token, and writes a small
JSON status file bot.py's refresh_youtube_login tool reads before
deciding whether to use oauth2 for a given lookup, and can also touch a
trigger file to force an immediate check instead of waiting for the next
timer tick.

First-time setup is NOT automatic: with no cached token yet (or a revoked
refresh token), the plugin's authorize() blocks on Google's device-code
flow and prints a verification URL + code to THIS SERVICE's own log - a
human has to visit that URL and enter the code once. Nothing here (or in
bot.py) can complete that step on its own.
"""
import json
import os
import time
import traceback
from pathlib import Path

import yt_dlp
from yt_dlp.utils.traversal import traverse_obj
from yt_dlp.utils import ExtractorError


def _patch_oauth2_plugin():
    """yt-dlp-youtube-oauth2 1.0.10's authorize()/refresh_token() are both
    broken against Google's current device-code endpoint, confirmed by
    hand against the real endpoint while building this:
      - The token-poll/refresh POST now comes back with a non-200 HTTP
        status even for the normal "authorization_pending" case, which
        the plugin's plain _download_json() call treats as fatal and
        raises on, before ever looking at the JSON error body.
      - The token-poll POST sends the device code under the key "code" -
        Google now requires the RFC 8628 key "device_code" instead, and
        silently returns {"error": "invalid_request"} for the old key.
    Patched to pass expected_status=(lambda: True) (parse the body
    regardless of HTTP status) and use the correct field name - otherwise
    copies the plugin's own logic unchanged."""
    from yt_dlp_plugins.extractor import youtubeoauth as mod

    def authorize(self):
        code_response = self._download_json(
            'https://www.youtube.com/o/oauth2/device/code',
            video_id='oauth2',
            note='Initializing OAuth2 Authorization Flow',
            data=json.dumps({
                'client_id': mod._CLIENT_ID,
                'scope': mod._SCOPES,
                'device_id': __import__('uuid').uuid4().hex,
                'device_model': 'ytlr::',
            }).encode(),
            headers={'Content-Type': 'application/json', '__youtube_oauth__': True})

        verification_url = code_response['verification_url']
        user_code = code_response['user_code']
        self.to_screen(f'To give yt-dlp access to your account, go to  {verification_url}  and enter code  {user_code}')

        while True:
            token_response = self._download_json(
                'https://www.youtube.com/o/oauth2/token',
                video_id='oauth2',
                note=False,
                expected_status=lambda status: True,
                data=json.dumps({
                    'client_id': mod._CLIENT_ID,
                    'client_secret': mod._CLIENT_SECRET,
                    'device_code': code_response['device_code'],
                    'grant_type': 'urn:ietf:params:oauth:grant-type:device_code',
                }).encode(),
                headers={'Content-Type': 'application/json', '__youtube_oauth__': True})

            error = traverse_obj(token_response, 'error')
            if error:
                # authorization_pending is the normal "not yet confirmed"
                # case. slow_down/internal_failure are real codes Google's
                # device-flow token endpoint returns intermittently while
                # still polling - confirmed the hard way, a live run here
                # hit internal_failure a few polls in and gave up instantly
                # otherwise, well before a human could plausibly have
                # finished the sign-in. Both are meant to be retried, not
                # treated as fatal (slow_down additionally wants a longer
                # interval, per the device-flow spec).
                if error in ('authorization_pending', 'internal_failure'):
                    time.sleep(code_response['interval'])
                    continue
                elif error == 'slow_down':
                    code_response['interval'] += 5
                    time.sleep(code_response['interval'])
                    continue
                elif error == 'expired_token':
                    self.report_warning('The device code has expired, restarting authorization flow')
                    return self.authorize()
                else:
                    raise ExtractorError(f'Unhandled OAuth2 Error: {error}')

            self.to_screen('Authorization successful')
            return {
                'access_token': token_response['access_token'],
                'expires': __import__('datetime').datetime.now(__import__('datetime').timezone.utc).timestamp() + token_response['expires_in'],
                'refresh_token': token_response['refresh_token'],
                'token_type': token_response['token_type'],
            }

    def refresh_token(self, refresh_token):
        token_response = self._download_json(
            'https://www.youtube.com/o/oauth2/token',
            video_id='oauth2',
            note='Refreshing OAuth2 Token',
            expected_status=lambda status: True,
            data=json.dumps({
                'client_id': mod._CLIENT_ID,
                'client_secret': mod._CLIENT_SECRET,
                'refresh_token': refresh_token,
                'grant_type': 'refresh_token',
            }).encode(),
            headers={'Content-Type': 'application/json', '__youtube_oauth__': True})
        error = traverse_obj(token_response, 'error')
        if error:
            self.report_warning(f'Failed to refresh access token: {error}. Restarting authorization flow')
            return self.authorize()

        return {
            'access_token': token_response['access_token'],
            'expires': __import__('datetime').datetime.now(__import__('datetime').timezone.utc).timestamp() + token_response['expires_in'],
            'token_type': token_response['token_type'],
            'refresh_token': token_response.get('refresh_token', refresh_token),
        }

    mod.YouTubeOAuth2Handler.authorize = authorize
    mod.YouTubeOAuth2Handler.refresh_token = refresh_token


_patch_oauth2_plugin()

ROOT = Path(__file__).resolve().parent.parent.parent
STATUS_FILE = Path(os.environ.get("YOUTUBE_OAUTH_STATUS_FILE", ROOT / "run" / "youtube-oauth-status.json"))
TRIGGER_FILE = Path(os.environ.get("YOUTUBE_OAUTH_TRIGGER_FILE", ROOT / "run" / "requests" / "youtube-oauth-refresh-now"))
CHECK_INTERVAL = float(os.environ.get("YOUTUBE_OAUTH_CHECK_INTERVAL", "1800"))  # 30 min

# A real (tiny, always-available) video - just enough to make yt-dlp
# initialize the extractor and run its login/oauth path. download=False
# below means nothing is actually fetched beyond that.
_PROBE_URL = "https://www.youtube.com/watch?v=dQw4w9WgXcQ"

_YTDL_OPTS = {
    # NOT quiet: the device-code verification URL/code (the one message
    # that actually matters here) is printed via yt-dlp's to_screen(),
    # which quiet=True silently swallows entirely - confirmed the hard way,
    # the first deploy of this service sat blocked on the device-code poll
    # loop for a full 30 minutes with nothing in its own log to show it.
    "no_warnings": True,
    "username": "oauth2",
    "password": "",
    # The plugin's token is for Google's TV/device-flow client, but yt-dlp's
    # normal "next"/initial-data API call declares clientName=WEB regardless
    # of auth method - YouTube now 400s on that mismatch ("Request contains
    # an invalid argument"). Skipping that call and using tv_embedded for
    # the actual player/format lookup is the one combination confirmed (by
    # hand) to get real playable formats back under this OAuth2 token - see
    # bot.py's _ytdl_opts, which needs the exact same extractor-args for
    # its own real lookups to work, not just this probe.
    "extractor_args": {"youtube": {"player_skip": ["webpage", "initial_data"], "player_client": ["tv_embedded"]}},
    # yt-dlp needs to solve a JS signature challenge to get real stream
    # URLs back at all - see start.sh's node-runtime/ PATH prepend, which
    # this service now also gets (it didn't before, since this extractor
    # call never used to need real formats, just a login).
    "js_runtimes": {"node": {}},
}


def _write_status(ok: bool, message: str):
    STATUS_FILE.parent.mkdir(parents=True, exist_ok=True)
    STATUS_FILE.write_text(json.dumps({
        "ok": ok,
        "message": message[:500],
        "checked_at": time.time(),
    }))


def _check_or_refresh() -> None:
    try:
        with yt_dlp.YoutubeDL(_YTDL_OPTS) as ydl:
            ydl.extract_info(_PROBE_URL, download=False)
        print("[youtube-oauth] token OK", flush=True)
        _write_status(True, "token valid")
    except Exception as e:
        print(f"[youtube-oauth] check/refresh failed: {e}", flush=True)
        traceback.print_exc()
        _write_status(False, str(e))


def main():
    print(f"[youtube-oauth] starting, checking every {CHECK_INTERVAL:.0f}s", flush=True)
    _check_or_refresh()
    last = time.monotonic()
    while True:
        if TRIGGER_FILE.exists():
            try:
                TRIGGER_FILE.unlink()
            except FileNotFoundError:
                pass
            print("[youtube-oauth] refresh requested", flush=True)
            _check_or_refresh()
            last = time.monotonic()
            continue
        if time.monotonic() - last >= CHECK_INTERVAL:
            _check_or_refresh()
            last = time.monotonic()
        time.sleep(2)


if __name__ == "__main__":
    main()
