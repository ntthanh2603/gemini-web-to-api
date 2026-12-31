# GWeb Account Switch

A minimal Manifest V3 Chrome extension for **1-Click account switching** against a local [`gemini-web-to-api`](https://github.com/ntthanh2603/gemini-web-to-api) server.

## Features

- **1-Click Push**: Switches the running server to the exact Google account of the currently active `gemini.google.com` tab (no background worker, no auto-push).
- **Multi-login slot support (`#1`, `#2`, `#3`, ...)**: Detects the active tab's Google multi-login slot and sends `{ cookies, auth_user }` to `POST /admin/cookies`. Non-Gemini tabs disable switching to prevent accidental slot mismatches.
- **Live account status**: Displays a color-coded status chip (`<account_id> • #N`) — green when connected, red on errors (`Rate limited (429)`, `Auth failed`, `HTTP 4xx/5xx`), gray when neutral (`Offline`, `Set API Key`) — alongside the active account email returned by the server.
- **Re-sync & rate-limit protection**: Computes a local 12-char SHA-256 fingerprint of the active tab's `__Secure-1PSID` via Web Crypto and shows `Re-sync This Account (#N)` when the server already uses that session, so an expired session can be refreshed; the server skips the push if the session is still healthy. Also guards against double-clicks and reports `HTTP 429` cleanly.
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
3. Click **Switch to This Account**.
4. Once the server verifies the session with Google, the status chip turns green and shows the active account email and ID.
