import { useEffect, useState } from "react";

/** "system" follows the OS setting; "light"/"dark" pin it. Stored per browser only. */
export type ThemeChoice = "system" | "light" | "dark";

const KEY = "sancho.theme";

function read(): ThemeChoice {
  try {
    const v = localStorage.getItem(KEY);
    return v === "light" || v === "dark" ? v : "system";
  } catch {
    return "system";
  }
}

export function useTheme(): [ThemeChoice, (t: ThemeChoice) => void] {
  const [choice, setChoice] = useState<ThemeChoice>(read);
  useEffect(() => {
    const root = document.documentElement;
    if (choice === "system") root.removeAttribute("data-theme");
    else root.setAttribute("data-theme", choice);
    try {
      if (choice === "system") localStorage.removeItem(KEY);
      else localStorage.setItem(KEY, choice);
    } catch {
      // storage blocked: the choice still applies for this page view
    }
  }, [choice]);
  return [choice, setChoice];
}
