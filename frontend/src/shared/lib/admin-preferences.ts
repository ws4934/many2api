type Preference = "settings.tab" | "accounts.provider" | "accounts.muse.view";

export function preferredOption<T extends string>(options: readonly T[], requested: string | null, preferred: string | null): T {
  return options.find((value) => value === requested) ?? options.find((value) => value === preferred) ?? options[0];
}

export function readPreference(adminId: string | undefined, name: Preference): string | null {
  if (!adminId) return null;
  try {
    return window.localStorage.getItem(`many2api:${adminId}:${name}`);
  } catch {
    return null;
  }
}

export function writePreference(adminId: string | undefined, name: Preference, value: string) {
  if (!adminId) return;
  try {
    window.localStorage.setItem(`many2api:${adminId}:${name}`, value);
  } catch {
    // Browser storage is optional; in-memory controls still work.
  }
}
