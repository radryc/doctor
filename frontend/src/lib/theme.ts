export const THEME_KEY = "strata.theme";
export const LEGACY_THEME_KEY = "doctor.theme";
// Written by the landing page and the static demo before they standardised on
// `strata.theme`. Read it so a theme chosen there survives into the real UI.
export const LANDING_THEME_KEY = "strata-theme";

export const THEMES = [
  { id: "system", label: "System" },
  { id: "midnight", label: "Midnight" },
  { id: "daylight", label: "Daylight" },
  { id: "graphite", label: "Graphite" },
  { id: "ocean", label: "Ocean" },
  { id: "forest", label: "Forest" },
] as const;

export type Theme = (typeof THEMES)[number]["id"];
export type ResolvedTheme = Exclude<Theme, "system">;

export const DEFAULT_THEME: Theme = "system";

export function isTheme(value: string | null | undefined): value is Theme {
  return THEMES.some((theme) => theme.id === value);
}

export function resolveTheme(theme: Theme): ResolvedTheme {
  if (theme !== "system") return theme;
  try {
    if (window.matchMedia("(prefers-color-scheme: light)").matches) {
      return "daylight";
    }
  } catch {
    /* matchMedia unavailable */
  }
  return "midnight";
}

export function readStoredTheme(): Theme {
  try {
    const stored = localStorage.getItem(THEME_KEY);
    if (isTheme(stored)) return stored;
    for (const key of [LEGACY_THEME_KEY, LANDING_THEME_KEY]) {
      const legacy = localStorage.getItem(key);
      if (isTheme(legacy) && legacy !== "system") {
        try {
          localStorage.setItem(THEME_KEY, legacy);
        } catch {
          /* localStorage unavailable */
        }
        return legacy;
      }
    }
  } catch {
    /* localStorage unavailable */
  }
  return DEFAULT_THEME;
}

export function applyTheme(theme: Theme, persist = true): void {
  const next = isTheme(theme) ? theme : DEFAULT_THEME;
  const resolved = resolveTheme(next);
  document.documentElement.setAttribute("data-theme", resolved);
  document.documentElement.dataset.themePreference = next;
  if (persist) {
    try {
      localStorage.setItem(THEME_KEY, next);
    } catch {
      /* localStorage unavailable */
    }
  }
  window.dispatchEvent(
    new CustomEvent("strata:themechange", {
      detail: { preference: next, resolved },
    })
  );
}

// Keep a mounted picker in sync when the preference changes elsewhere: another
// tab, the demo shell, or a product surface embedding this UI.
export function watchThemePreference(onChange: (theme: Theme) => void): () => void {
  if (typeof window === "undefined") return () => {};
  const sync = () => onChange(readStoredTheme());
  const onStorage = (event: StorageEvent) => {
    if (
      !event.key ||
      event.key === THEME_KEY ||
      event.key === LEGACY_THEME_KEY ||
      event.key === LANDING_THEME_KEY
    ) {
      sync();
    }
  };
  window.addEventListener("storage", onStorage);
  window.addEventListener("strata:themechange", sync);
  return () => {
    window.removeEventListener("storage", onStorage);
    window.removeEventListener("strata:themechange", sync);
  };
}

let systemListenerAttached = false;

export function watchSystemTheme(): void {
  if (systemListenerAttached || typeof window === "undefined") return;
  systemListenerAttached = true;
  try {
    const media = window.matchMedia("(prefers-color-scheme: light)");
    const onChange = () => {
      if (readStoredTheme() === "system") applyTheme("system", false);
    };
    media.addEventListener?.("change", onChange);
  } catch {
    /* matchMedia unavailable */
  }
}
