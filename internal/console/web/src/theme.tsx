// Class-based dark mode persisted in localStorage, defaulting to the system
// preference (index.html applies it before first paint to avoid a flash).
import { createContext, useCallback, useContext, useEffect, useState, type ReactNode } from "react";
import { useLang } from "./i18n";

export type ThemePref = "system" | "light" | "dark";

const STORAGE_KEY = "krems3_theme";

function readPref(): ThemePref {
  try {
    const v = localStorage.getItem(STORAGE_KEY) ?? localStorage.getItem("darak_theme"); // the name before the rename
    if (v === "light" || v === "dark") return v;
  } catch {
    // storage blocked
  }
  return "system";
}

function systemDark(): boolean {
  return window.matchMedia?.("(prefers-color-scheme: dark)").matches ?? false;
}

const ThemeContext = createContext<{
  pref: ThemePref;
  dark: boolean;
  setPref: (p: ThemePref) => void;
}>(null!);

export function ThemeProvider({ children }: { children: ReactNode }) {
  const [pref, setPrefState] = useState<ThemePref>(readPref);
  const [sysDark, setSysDark] = useState(systemDark);
  const dark = pref === "dark" || (pref === "system" && sysDark);

  useEffect(() => {
    const mq = window.matchMedia?.("(prefers-color-scheme: dark)");
    if (!mq) return;
    const onChange = () => setSysDark(mq.matches);
    mq.addEventListener("change", onChange);
    return () => mq.removeEventListener("change", onChange);
  }, []);

  useEffect(() => {
    document.documentElement.classList.toggle("dark", dark);
    // the token block keys off the attribute; the class stays for anything that reads it
    document.documentElement.dataset.theme = dark ? "dark" : "light";
  }, [dark]);

  const setPref = useCallback((p: ThemePref) => {
    try {
      localStorage.removeItem("darak_theme");
      if (p === "system") localStorage.removeItem(STORAGE_KEY);
      else localStorage.setItem(STORAGE_KEY, p);
    } catch {
      // not persisted
    }
    setPrefState(p);
  }, []);

  return <ThemeContext.Provider value={{ pref, dark, setPref }}>{children}</ThemeContext.Provider>;
}

export function useTheme() {
  return useContext(ThemeContext);
}

export function ThemeToggle() {
  const { dark, setPref } = useTheme();
  const { t } = useLang();
  return (
    <button
      type="button"
      className="btn btn-ghost btn-icon"
      onClick={() => setPref(dark ? "light" : "dark")}
      title={dark ? t("themeLight") : t("themeDark")}
      aria-label={t("themeDark")}
      aria-pressed={dark}
    >
      {dark ? (
        // sun
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={1.6} className="h-[18px] w-[18px]" aria-hidden>
          <path
            strokeLinecap="round"
            strokeLinejoin="round"
            d="M12 3v2.25m6.364.386l-1.591 1.591M21 12h-2.25m-.386 6.364l-1.591-1.591M12 18.75V21m-4.773-4.227l-1.591 1.591M5.25 12H3m4.227-4.773L5.636 5.636M15.75 12a3.75 3.75 0 11-7.5 0 3.75 3.75 0 017.5 0z"
          />
        </svg>
      ) : (
        // moon
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth={1.6} className="h-[18px] w-[18px]" aria-hidden>
          <path
            strokeLinecap="round"
            strokeLinejoin="round"
            d="M21.752 15.002A9.718 9.718 0 0118 15.75c-5.385 0-9.75-4.365-9.75-9.75 0-1.33.266-2.597.748-3.752A9.753 9.753 0 003 11.25C3 16.635 7.365 21 12.75 21a9.753 9.753 0 009.002-5.998z"
          />
        </svg>
      )}
    </button>
  );
}
