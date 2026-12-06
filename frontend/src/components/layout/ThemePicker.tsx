import { useEffect, useState } from "react";
import {
  THEMES,
  applyTheme,
  readStoredTheme,
  watchSystemTheme,
  watchThemePreference,
  type Theme,
} from "../../lib/theme";

export default function ThemePicker() {
  const [theme, setTheme] = useState<Theme>(() => readStoredTheme());

  useEffect(() => {
    applyTheme(theme);
    watchSystemTheme();
  }, [theme]);

  useEffect(
    () =>
      watchThemePreference((next) => {
        setTheme((previous) => (previous === next ? previous : next));
      }),
    []
  );

  return (
    <label className="theme-picker" title="Color theme">
      <span className="theme-picker-swatch" aria-hidden="true" />
      <select
        aria-label="Color theme"
        value={theme}
        onChange={(event) => {
          const next = event.target.value as Theme;
          setTheme(next);
        }}
      >
        {THEMES.map((item) => (
          <option key={item.id} value={item.id}>
            {item.label}
          </option>
        ))}
      </select>
    </label>
  );
}
