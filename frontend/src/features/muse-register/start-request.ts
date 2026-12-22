// A lost HTTP response is not proof that a task wasn't accepted. Keep only a
// random request key, never form data, across a retry or tab reload.
const pending = new Map<string, string>();
const lifetime = 30 * 60 * 1000;

function read(slot: string) {
  try { return sessionStorage.getItem(slot) ?? pending.get(slot); }
  catch { return pending.get(slot); }
}

function write(slot: string, value?: string) {
  if (value) pending.set(slot, value);
  else pending.delete(slot);
  try {
    if (value) sessionStorage.setItem(slot, value);
    else sessionStorage.removeItem(slot);
  } catch { /* In-memory retries also work when browser storage is unavailable. */ }
}

function newKey() {
  if (typeof crypto.randomUUID === "function") return crypto.randomUUID();
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) => byte.toString(16).padStart(2, "0")).join("");
}

export function beginStart(scope: string) {
  const slot = "many2api:muse.start:" + scope;
  const [previous, expires] = read(slot)?.split(":") ?? [];
  const now = Date.now();
  const valid = previous && /^[a-f0-9-]{32,36}$/.test(previous) && Number(expires) > now && Number(expires) <= now + lifetime;
  const key = valid ? previous : newKey();
  const record = key + ":" + (valid ? expires : now + lifetime);
  write(slot, record);
  return {
    key,
    finish() {
      // A late response for a previous request must not clear a new key.
      if (read(slot) === record) write(slot);
    },
  };
}
