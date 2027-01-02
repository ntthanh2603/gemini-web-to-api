const DEFAULT_SERVER_URL = "http://127.0.0.1:4981";
const FINGERPRINT_LEN = 12;
const MODELS_CACHE_TTL_MS = 5 * 60 * 1000;

const serverDot = document.getElementById("serverDot");
const serverPill = document.getElementById("serverPill");
const tabBadge = document.getElementById("tabBadge");
const checkBtn = document.getElementById("checkBtn");
const serverChip = document.getElementById("serverChip");
const serverActiveEmail = document.getElementById("serverActiveEmail");
const modelsList = document.getElementById("modelsList");
const switchBtn = document.getElementById("switchBtn");
const messageBar = document.getElementById("messageBar");
const lastSync = document.getElementById("lastSync");
const settingsToggle = document.getElementById("settingsToggle");
const settingsPanel = document.getElementById("settingsPanel");
const serverUrlInput = document.getElementById("serverUrlInput");
const apiKeyInput = document.getElementById("apiKeyInput");
const saveSettingsBtn = document.getElementById("saveSettingsBtn");

let currentConfig = {
  serverUrl: DEFAULT_SERVER_URL,
  apiKey: ""
};
let sessionHeader = "";
let sessionReady = false;
let tabPsidHash = "";
let tabPsidtsHash = "";
let currentTabIsGemini = false;
let currentTabAuthUser = "";
let serverOk = false;
let serverState = null;
let serverFingerprint = "";
let serverPsidtsFingerprint = "";
let serverAuthUser = "";
let serverHealthy = true;
let serverLastError = "";
let isSwitching = false;
let isChecking = false;
let modelsCache = {
  models: [],
  fetchedAt: 0,
  accountKey: ""
};

function normalizeAuthUser(raw) {
  const trimmed = String(raw ?? "").trim();
  if (!trimmed || trimmed === "0") return "";
  if (!/^\d+$/.test(trimmed)) return "";
  const n = parseInt(trimmed, 10);
  return n === 0 ? "" : String(n);
}

// Human-friendly 1-based account label (#1, #2, #3...) hiding raw URL slots.
function formatAccountNumber(authUser) {
  const norm = normalizeAuthUser(authUser);
  const idx = norm ? parseInt(norm, 10) : 0;
  return `#${idx + 1}`;
}

// Scrub internal implementation terms from user-facing messages.
function formatUserError(raw) {
  const cleaned = String(raw || "").trim();
  if (!cleaned) return "";
  return cleaned.replace(/\bcookies?\b/gi, (m) => (m[0] === "C" ? "Session" : "session"));
}

// Matches server cookieFingerprint(): lowercase hex of SHA-256(value), first 12 chars.
async function computeShortSha256(value) {
  if (!value) return "";
  const cleaned = String(value).trim().replace(/^"|"$/g, "");
  if (!cleaned) return "";
  const bytes = new TextEncoder().encode(cleaned);
  const digest = await crypto.subtle.digest("SHA-256", bytes);
  return Array.from(new Uint8Array(digest))
    .map((b) => b.toString(16).padStart(2, "0"))
    .join("")
    .slice(0, FINGERPRINT_LEN);
}

function parseGeminiAuthUserFromUrl(rawUrl) {
  try {
    const u = new URL(rawUrl);
    if (u.origin !== "https://gemini.google.com") {
      return { isGemini: false, authUser: "" };
    }
    const match = u.pathname.match(/^\/u\/(\d+)(?:\/|$)/);
    return {
      isGemini: true,
      authUser: normalizeAuthUser(match ? match[1] : u.searchParams.get("authuser"))
    };
  } catch {
    return { isGemini: false, authUser: "" };
  }
}

async function detectActiveTabSlot() {
  try {
    const tabs = await chrome.tabs.query({ active: true, currentWindow: true });
    const tabUrl = tabs && tabs[0] && tabs[0].url ? tabs[0].url : "";
    const parsed = parseGeminiAuthUserFromUrl(tabUrl);
    currentTabIsGemini = parsed.isGemini;
    currentTabAuthUser = parsed.authUser;
  } catch {
    currentTabIsGemini = false;
    currentTabAuthUser = "";
  }
  if (serverState) {
    renderServerActive(serverState);
  } else {
    updateSwitchState();
  }
}

function normalizeUrl(url) {
  return (url || DEFAULT_SERVER_URL).trim().replace(/\/+$/, "");
}

// Plain http is only safe on this machine: requests carry the Google session and API key.
function isInsecureRemoteUrl(url) {
  try {
    const u = new URL(url);
    return u.protocol === "http:" && !["localhost", "127.0.0.1", "[::1]"].includes(u.hostname);
  } catch {
    return false;
  }
}

function showMessage(text, kind = "ok") {
  messageBar.textContent = text;
  messageBar.className = `message message-${kind}`;
}

function clearMessage() {
  messageBar.className = "message hidden";
  messageBar.textContent = "";
}

function setServerPill(url) {
  try {
    const u = new URL(url);
    serverPill.textContent = u.host;
  } catch {
    serverPill.textContent = url.replace(/^https?:\/\//, "");
  }
}

function isAlreadyActive() {
  return (
    serverOk &&
    currentTabIsGemini &&
    Boolean(tabPsidHash) &&
    Boolean(serverFingerprint) &&
    tabPsidHash === serverFingerprint &&
    currentTabAuthUser === serverAuthUser
  );
}

function hasLocalSessionDrift() {
  return (
    serverOk &&
    serverHealthy &&
    Boolean(tabPsidHash) &&
    Boolean(serverFingerprint) &&
    tabPsidHash === serverFingerprint &&
    Boolean(tabPsidtsHash) &&
    Boolean(serverPsidtsFingerprint) &&
    tabPsidtsHash !== serverPsidtsFingerprint
  );
}

function updateSwitchState() {
  checkBtn.disabled = isChecking || isSwitching || !currentConfig.apiKey || !serverOk;
  checkBtn.textContent = isChecking ? "Checking..." : "Check";

  if (isSwitching) {
    switchBtn.disabled = true;
    switchBtn.textContent = "Switching...";
    return;
  }

  const canPush = Boolean(sessionReady && currentTabIsGemini && currentConfig.apiKey);

  if (isAlreadyActive()) {
    if (!serverHealthy) {
      switchBtn.textContent = "Reconnect This Account";
      switchBtn.disabled = !canPush;
      return;
    }
    if (hasLocalSessionDrift()) {
      switchBtn.textContent = `Re-sync This Account (${formatAccountNumber(currentTabAuthUser)})`;
      switchBtn.disabled = !canPush;
      return;
    }
    switchBtn.textContent = `Already Active (${formatAccountNumber(currentTabAuthUser)})`;
    switchBtn.disabled = true;
    return;
  }

  switchBtn.textContent = "Switch to This Account";
  switchBtn.disabled = !canPush;
}

function formatShortId(raw) {
  if (!raw) return "—";
  const clean = String(raw).trim();
  return clean.length > 12 ? clean.slice(0, 12) : clean;
}

function formatRelativeTime(iso) {
  if (!iso) return "Not synced yet";
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return "Last sync: unknown";
  const diffSec = Math.max(0, Math.floor((Date.now() - ts) / 1000));
  if (diffSec < 60) return `Last sync: ${diffSec}s ago`;
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) return `Last sync: ${diffMin}m ago`;
  const diffHr = Math.floor(diffMin / 60);
  return `Last sync: ${diffHr}h ago`;
}

function setServerEmpty(chipText, tone = "muted") {
  serverOk = false;
  serverState = null;
  serverFingerprint = "";
  serverPsidtsFingerprint = "";
  serverAuthUser = "";
  serverHealthy = true;
  serverLastError = "";
  serverChip.textContent = chipText;
  serverChip.className = `chip chip-id chip-${tone}`;
  serverChip.title = "";
  serverActiveEmail.textContent = "";
  serverActiveEmail.title = "";
  serverActiveEmail.className = "active-email hidden";
  updateSwitchState();
}

function renderServerActive(state) {
  serverState = state || null;
  serverFingerprint = state && state.hash ? String(state.hash).trim().toLowerCase() : "";
  serverPsidtsFingerprint = state && state.psidtsHash
    ? String(state.psidtsHash).trim().toLowerCase()
    : "";
  serverAuthUser = state ? normalizeAuthUser(state.authUser) : "";
  serverHealthy = state && typeof state.healthy === "boolean" ? state.healthy : true;
  serverLastError = state && state.lastError ? formatUserError(state.lastError) : "";
  serverOk = Boolean(serverFingerprint);

  const accountId = state && state.accountId ? String(state.accountId).trim().toLowerCase() : "";
  const accountEmail = state && state.accountEmail ? String(state.accountEmail).trim() : "";
  const slotLabel = formatAccountNumber(serverAuthUser);
  const displayId = formatShortId(accountId || serverFingerprint);

  if (!serverHealthy) {
    serverDot.className = "dot dot-err";
    serverChip.textContent = `Session expired • ${slotLabel}`;
    serverChip.className = "chip chip-id chip-err";
    serverChip.title = serverLastError || "Active server session expired";
    serverActiveEmail.className = "active-email active-email-err";
  } else {
    serverDot.className = "dot dot-ok";
    serverChip.textContent = displayId && displayId !== "—"
      ? `${displayId} • ${slotLabel}`
      : slotLabel;
    serverChip.className = "chip chip-id chip-ok";
    serverChip.title = accountId || serverFingerprint || slotLabel;
    serverActiveEmail.className = "active-email";
  }

  const primaryText = accountEmail || `Account ${slotLabel}`;
  serverActiveEmail.textContent = primaryText;
  serverActiveEmail.title = accountEmail || `${primaryText} (${displayId})`;
  updateSwitchState();
}

function renderModels(models) {
  modelsList.innerHTML = "";
  if (!models || models.length === 0) {
    const empty = document.createElement("span");
    empty.className = "chip";
    empty.textContent = "—";
    modelsList.appendChild(empty);
    return;
  }
  for (const id of models) {
    const chip = document.createElement("span");
    chip.className = "chip";
    chip.textContent = id.replace(/^gemini-/, "");
    chip.title = id;
    modelsList.appendChild(chip);
  }
}

function extractRawFingerprint(info) {
  if (!info || typeof info !== "object") return "";
  const raw =
    info.fingerprint ||
    info.psid_fingerprint ||
    info.psid_sha256 ||
    info.sha256 ||
    info.hash ||
    "";
  return raw ? String(raw).trim() : "";
}

function extractPsidtsFingerprint(info) {
  if (!info || typeof info !== "object") return "";
  const raw = info.psidts_fingerprint || "";
  return raw ? String(raw).trim().toLowerCase() : "";
}

function buildStateFromPayload(info, fallbackHash = "", fallbackAuthUser = "") {
  return {
    hash: extractRawFingerprint(info) || fallbackHash,
    psidtsHash: extractPsidtsFingerprint(info),
    authUser:
      info && info.auth_user !== undefined
        ? normalizeAuthUser(info.auth_user)
        : fallbackAuthUser,
    accountId: info && info.account_id ? String(info.account_id).trim().toLowerCase() : "",
    accountEmail: info && info.account_email ? String(info.account_email).trim() : "",
    healthy: info && typeof info.healthy === "boolean" ? info.healthy : true,
    lastError: info && info.last_error ? String(info.last_error).trim() : ""
  };
}

async function readBrowserSession() {
  try {
    const urls = ["https://gemini.google.com/app", "https://gemini.google.com/"];
    const queries = [
      chrome.cookies.getAll({ domain: ".google.com" }).catch(() => []),
      chrome.cookies.getAll({ domain: ".google.com", partitionKey: {} }).catch(() => [])
    ];
    for (const url of urls) {
      queries.push(chrome.cookies.getAll({ url }).catch(() => []));
      queries.push(chrome.cookies.getAll({ url, partitionKey: {} }).catch(() => []));
    }
    const results = await Promise.all(queries);
    const allItems = results.flat().filter(
      (c) =>
        c &&
        (c.domain === ".google.com" ||
          c.domain === "gemini.google.com" ||
          c.domain === "google.com")
    );
    const nowSec = Date.now() / 1000;

    // Keep non-expired, non-empty entries matching /app; prefer unpartitioned > exact host > longest path > latest expiry.
    const byName = new Map();
    for (const c of allItems) {
      if (!c.name || typeof c.value !== "string" || c.value.length === 0) continue;
      if (c.expirationDate && c.expirationDate < nowSec) continue;
      if (c.path && c.path !== "/" && !"/app".startsWith(c.path)) continue;

      const prev = byName.get(c.name);
      if (!prev) {
        byName.set(c.name, c);
        continue;
      }

      const cUnpart = c.partitionKey ? 0 : 1;
      const pUnpart = prev.partitionKey ? 0 : 1;
      if (cUnpart !== pUnpart) {
        if (cUnpart > pUnpart) byName.set(c.name, c);
        continue;
      }

      const cExact = c.domain === "gemini.google.com" ? 1 : 0;
      const pExact = prev.domain === "gemini.google.com" ? 1 : 0;
      if (cExact !== pExact) {
        if (cExact > pExact) byName.set(c.name, c);
        continue;
      }

      const cPathLen = (c.path || "").length;
      const pPathLen = (prev.path || "").length;
      if (cPathLen !== pPathLen) {
        if (cPathLen > pPathLen) byName.set(c.name, c);
        continue;
      }

      const cExp = c.expirationDate || Number.MAX_SAFE_INTEGER;
      const pExp = prev.expirationDate || Number.MAX_SAFE_INTEGER;
      if (cExp > pExp) {
        byName.set(c.name, c);
      }
    }

    const psidEntry = byName.get("__Secure-1PSID");
    const psidtsEntry = byName.get("__Secure-1PSIDTS");

    if (psidEntry && psidtsEntry) {
      sessionHeader = Array.from(byName.entries())
        .map(([k, c]) => `${k}=${c.value}`)
        .join("; ");
      [tabPsidHash, tabPsidtsHash] = await Promise.all([
        computeShortSha256(psidEntry.value),
        computeShortSha256(psidtsEntry.value)
      ]);
      sessionReady = true;
      if (currentTabIsGemini) {
        const slot = formatAccountNumber(currentTabAuthUser);
        tabBadge.textContent = `Ready (${slot})`;
        tabBadge.className = "badge badge-ok";
        tabBadge.title = `Gemini account ${slot}`;
      } else {
        tabBadge.textContent = "Open Gemini tab";
        tabBadge.className = "badge badge-muted";
        tabBadge.title = "Open https://gemini.google.com to select an account";
        if (!messageBar.textContent) {
          showMessage("Open a gemini.google.com tab to switch to its account.", "noop");
        }
      }
    } else {
      sessionHeader = "";
      tabPsidHash = "";
      tabPsidtsHash = "";
      sessionReady = false;
      tabBadge.textContent = "Sign in required";
      tabBadge.className = "badge badge-err";
      tabBadge.title = "Sign in to gemini.google.com in this browser profile";
    }
  } catch (err) {
    sessionReady = false;
    tabPsidHash = "";
    tabPsidtsHash = "";
    tabBadge.textContent = "Session read error";
    tabBadge.className = "badge badge-err";
    showMessage(`Session read error: ${err.message}`, "err");
  }
  if (serverState) {
    renderServerActive(serverState);
  } else {
    updateSwitchState();
  }
}

function makeModelsAccountKey(state) {
  if (!state) return "";
  const idPart = state.accountId || state.hash || "";
  return `${idPart}#${state.authUser || ""}`;
}

async function fetchAndCacheModels(accountKey) {
  try {
    const modelRes = await fetch(`${currentConfig.serverUrl}/openai/v1/models`);
    if (!modelRes.ok) return;
    const mData = await modelRes.json();
    const ids = Array.isArray(mData.data) ? mData.data.map((m) => m.id) : [];
    modelsCache = {
      models: ids,
      fetchedAt: Date.now(),
      accountKey
    };
    renderModels(ids);
    await chrome.storage.local.set({
      models: ids,
      modelsFetchedAt: modelsCache.fetchedAt,
      modelsAccountKey: accountKey
    });
  } catch {
    // Keep previously rendered cached models if the model list request fails.
  }
}

async function refreshServerStatus(forceModels = false) {
  setServerPill(currentConfig.serverUrl);
  if (!currentConfig.apiKey) {
    serverDot.className = "dot dot-muted";
    setServerEmpty("Set API Key", "muted");
    renderModels([]);
    settingsPanel.classList.remove("hidden");
    return null;
  }

  try {
    const statusRes = await fetch(`${currentConfig.serverUrl}/admin/cookies`, {
      headers: { Authorization: `Bearer ${currentConfig.apiKey}` }
    });

    if (!statusRes.ok) {
      serverDot.className = "dot dot-err";
      let label = `HTTP ${statusRes.status}`;
      if (statusRes.status === 429) {
        label = "Rate limited (429)";
      } else if (statusRes.status === 401 || statusRes.status === 403) {
        label = "Auth failed";
      } else if (statusRes.status === 503) {
        label = "No active session";
      }
      setServerEmpty(label, "err");
      return null;
    }

    const info = await statusRes.json();
    const state = buildStateFromPayload(info);
    renderServerActive(state);

    const updatedAt = info.updated_at || info.last_updated || info.lastUpdate;
    if (updatedAt) {
      lastSync.textContent = formatRelativeTime(updatedAt);
    }

    const accountKey = makeModelsAccountKey(state);
    const cacheExpired = Date.now() - modelsCache.fetchedAt >= MODELS_CACHE_TTL_MS;
    const accountChanged = modelsCache.accountKey !== accountKey;
    if (forceModels || modelsCache.models.length === 0 || cacheExpired || accountChanged) {
      await fetchAndCacheModels(accountKey);
    } else {
      renderModels(modelsCache.models);
    }
    return state;
  } catch {
    serverDot.className = "dot dot-err";
    setServerEmpty("Offline", "muted");
    return null;
  }
}

async function checkServerSession() {
  if (isChecking || isSwitching || !currentConfig.apiKey || !serverOk) return;
  clearMessage();
  isChecking = true;
  updateSwitchState();

  try {
    const res = await fetch(`${currentConfig.serverUrl}/admin/cookies/check`, {
      method: "POST",
      headers: { Authorization: `Bearer ${currentConfig.apiKey}` }
    });

    const text = await res.text();
    let payload = {};
    try {
      payload = text ? JSON.parse(text) : {};
    } catch {
      payload = { raw: text };
    }

    if (res.status === 429) {
      showMessage("Rate limited — wait a few seconds and try again.", "err");
    } else if (res.status === 401 || res.status === 403) {
      showMessage("Auth failed — check Admin API Key in Settings.", "err");
    } else if (res.status === 503) {
      serverDot.className = "dot dot-err";
      setServerEmpty("No active session", "err");
      showMessage("No active session on server.", "err");
    } else if (!res.ok) {
      const errMsg = formatUserError(payload.error || payload.message || `HTTP ${res.status}`);
      showMessage(`Check failed: ${errMsg}`, "err");
    } else {
      const nextState = buildStateFromPayload(payload);
      renderServerActive(nextState);
      const slot = formatAccountNumber(nextState.authUser);

      if (nextState.healthy) {
        showMessage(`Session is healthy (${slot}).`, "ok");
      } else {
        const reason = formatUserError(nextState.lastError);
        showMessage(
          reason
            ? `Session expired (${slot}): ${reason}.`
            : `Session expired (${slot}). Click Reconnect to refresh.`,
          "err"
        );
      }
    }
  } catch (err) {
    showMessage(`Cannot reach server: ${err.message}`, "err");
  } finally {
    isChecking = false;
    updateSwitchState();
  }
}

async function switchAccount() {
  if (isSwitching || isChecking) return;
  clearMessage();
  if (!sessionReady || !sessionHeader) {
    showMessage("Sign in to gemini.google.com first.", "err");
    return;
  }
  if (!currentTabIsGemini) {
    showMessage("Open a gemini.google.com tab first so the right account is selected.", "err");
    return;
  }
  if (!currentConfig.apiKey) {
    settingsPanel.classList.remove("hidden");
    showMessage("Enter Admin API Key in Settings.", "err");
    return;
  }

  isSwitching = true;
  updateSwitchState();

  try {
    const res = await fetch(`${currentConfig.serverUrl}/admin/cookies`, {
      method: "POST",
      headers: {
        Authorization: `Bearer ${currentConfig.apiKey}`,
        "Content-Type": "application/json"
      },
      body: JSON.stringify({
        cookies: sessionHeader,
        auth_user: currentTabAuthUser
      })
    });

    const text = await res.text();
    let payload = {};
    try {
      payload = text ? JSON.parse(text) : {};
    } catch {
      payload = { raw: text };
    }

    if (res.status === 429) {
      showMessage("Rate limited — wait a few seconds and try again.", "err");
    } else if (!res.ok) {
      const errMsg = formatUserError(payload.error || payload.message || `HTTP ${res.status}`);
      showMessage(`Failed: ${errMsg}`, "err");
    } else {
      await chrome.storage.local.set({ lastSyncAt: new Date().toISOString() });

      const nextState = buildStateFromPayload(payload, tabPsidHash, currentTabAuthUser);
      if (!nextState.psidtsHash && tabPsidtsHash) {
        nextState.psidtsHash = tabPsidtsHash;
      }
      renderServerActive(nextState);
      lastSync.textContent = payload.updated_at
        ? formatRelativeTime(payload.updated_at)
        : "Last sync: just now";

      const activeSlot = formatAccountNumber(nextState.authUser);
      const activeName = nextState.accountEmail || "";

      if (payload.status === "noop") {
        showMessage(
          activeName
            ? `Already active (${activeSlot}, ${activeName}).`
            : `Already active (${activeSlot}).`,
          "noop"
        );
      } else {
        showMessage(
          activeName
            ? `Switched to ${activeSlot} (${activeName})!`
            : `Switched to ${activeSlot}!`,
          "ok"
        );
      }

      const accountKey = makeModelsAccountKey(nextState);
      const cacheExpired = Date.now() - modelsCache.fetchedAt >= MODELS_CACHE_TTL_MS;
      const accountChanged = modelsCache.accountKey !== accountKey;
      if (accountChanged || modelsCache.models.length === 0 || cacheExpired) {
        await fetchAndCacheModels(accountKey);
      }
    }
  } catch (err) {
    showMessage(`Cannot reach server: ${err.message}`, "err");
  } finally {
    isSwitching = false;
    updateSwitchState();
  }
}

settingsToggle.addEventListener("click", () => {
  settingsPanel.classList.toggle("hidden");
});

saveSettingsBtn.addEventListener("click", async () => {
  const serverUrl = normalizeUrl(serverUrlInput.value);
  if (isInsecureRemoteUrl(serverUrl)) {
    showMessage("Use https:// for a server that is not on this computer.", "err");
    return;
  }
  currentConfig = {
    serverUrl,
    apiKey: apiKeyInput.value.trim()
  };
  await chrome.storage.local.set(currentConfig);
  settingsPanel.classList.add("hidden");
  clearMessage();
  showMessage("Settings saved.", "ok");
  updateSwitchState();
  await refreshServerStatus();
});

checkBtn.addEventListener("click", checkServerSession);
switchBtn.addEventListener("click", switchAccount);

async function init() {
  const saved = await chrome.storage.local.get([
    "serverUrl",
    "apiKey",
    "lastSyncAt",
    "models",
    "modelsFetchedAt",
    "modelsAccountKey"
  ]);
  currentConfig = {
    serverUrl: normalizeUrl(saved.serverUrl || DEFAULT_SERVER_URL),
    apiKey: saved.apiKey || ""
  };
  modelsCache = {
    models: Array.isArray(saved.models) ? saved.models : [],
    fetchedAt: Number(saved.modelsFetchedAt) || 0,
    accountKey: typeof saved.modelsAccountKey === "string" ? saved.modelsAccountKey : ""
  };
  if (modelsCache.models.length > 0) {
    renderModels(modelsCache.models);
  }
  serverUrlInput.value = currentConfig.serverUrl;
  apiKeyInput.value = currentConfig.apiKey;
  if (saved.lastSyncAt) {
    lastSync.textContent = formatRelativeTime(saved.lastSyncAt);
  }

  await detectActiveTabSlot();
  await Promise.all([readBrowserSession(), refreshServerStatus()]);
}

init();
