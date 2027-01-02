# GWeb Account Switch

A minimal Manifest V3 Chrome extension for **1-Click account switching** against a local [`gemini-web-to-api`](https://github.com/ntthanh2603/gemini-web-to-api) server.

## Features

- **1-Click Push**: Switches the running server to the exact Google account of the currently active `gemini.google.com` tab (no background worker, no auto-push).
- **Multi-login slot support (`#1`, `#2`, `#3`, ...)**: Detects the active tab's Google multi-login slot and sends `{ cookies, auth_user }` to `POST /admin/cookies`. Non-Gemini tabs disable switching to prevent accidental slot mismatches.
- **Live session health & silent re-sync**: Displays a calm green/red/gray status chip (`<account_id> • #N`) — green when healthy (silently unlocking `Re-sync This Account (#N)` if the browser session rotated ahead of the server), red when expired (`Session expired • #N`, unlocking `Reconnect This Account`) or on errors (`Rate limited (429)`, `Auth failed`, `HTTP 4xx/5xx`), and gray when neutral (`Offline`, `Set API Key`) — alongside the active account email returned by the server.
- **On-demand `Check` button**: Click **Check** next to `Server Active` to trigger a single rate-limited live verification (`POST /admin/cookies/check`) against Google whenever you suspect the server session has expired.
- **Duplicate-push & rate-limit protection**: Computes local 12-char SHA-256 fingerprints via Web Crypto, locks the primary button as `Already Active (#N)` when healthy and in sync, silently unlocks `Re-sync This Account (#N)` when rotated or `Reconnect This Account` when expired, guards against double-clicks, and reports `HTTP 429` cleanly.
- **5-minute model cache**: Caches `/openai/v1/models` in `chrome.storage.local` for 5 minutes and only refreshes when expired, when the account changes, or immediately after a switch.

## Permissions

- `activeTab`: Reads the active tab URL to determine which Google account slot is open on `gemini.google.com`.
- `cookies`: Reads the browser profile's Google session tokens only when you click to open the popup or switch accounts.
- `storage`: Stores the Server URL, Admin API Key, last sync time, and cached model list locally in the browser.
- `host_permissions`: `*://*.google.com/*`, `http://127.0.0.1/*`, and `http://localhost/*`.

No `background.js` service worker is included, and no data is sent anywhere except your configured local server URL.

## Setup

1. Enable the admin endpoint on your server by setting `GEMINI_COOKIE_API_KEY` in `.env` and starting `gemini-web-to-api`.
2. Open `chrome://extensions` in Chrome (or any Chromium browser).
3. Enable **Developer mode**.
4. Click **Load unpacked** and select `chrome_extension/gweb-account-switch`.
5. Open the extension popup, click **Settings**, enter your **Server URL** (default: `http://127.0.0.1:4981`; servers on another machine need `https://`) and **Admin API Key**, then click **Save Settings**.

## Usage

1. Open the `gemini.google.com` tab for the account you want the server to use (`#1`, `#2`, `#3`, ...).
2. Click the **GWeb Account Switch** icon.
3. Click **Switch to This Account** (or **Re-sync This Account (#N)** / **Reconnect This Account** when rotated or expired).
4. Use **Check** next to `Server Active` at any time to verify the live server session on demand.
