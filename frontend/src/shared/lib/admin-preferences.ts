type Preference = "settings.tab" | "accounts.provider" | "accounts.muse.view" | "muse.registration";

// An in-progress task belongs to its own tab, not every admin window.
function storage(name: Preference) {
  return name === "muse.registration" ? window.sessionStorage : window.localStorage;
}

export function preferredOption<T extends string>(options: readonly T[], requested: string | null, preferred: string | null): T {
  return options.find((value) => value === requested) ?? options.find((value) => value === preferred) ?? options[0];
}

export function readPreference(adminId: string | undefined, name: Preference): string | null {
  if (!adminId) return null;
  try {
    return storage(name).getItem(`many2api:${adminId}:${name}`);
  } catch {
    return null;
  }
}

export function writePreference(adminId: string | undefined, name: Preference, value: string) {
  if (!adminId) return;
  try {
    storage(name).setItem(`many2api:${adminId}:${name}`, value);
  } catch {
    // Browser storage is optional; in-memory controls still work.
  }
}
