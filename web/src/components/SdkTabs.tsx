import { useState } from "react";
import { SDKS, type Sdk } from "../sdkPrompt";

const LANG_KEY = "sancho.sdkLanguage";

function savedLanguage(): Sdk["id"] {
  try {
    const v = localStorage.getItem(LANG_KEY);
    if (SDKS.some((s) => s.id === v)) return v as Sdk["id"];
  } catch {
    // storage unavailable: use the default
  }
  return "typescript";
}

/** The SDK language the person picked last (remembered across pages). */
export function useSdkLanguage(): [Sdk, (id: Sdk["id"]) => void] {
  const [lang, setLang] = useState<Sdk["id"]>(savedLanguage);
  const choose = (id: Sdk["id"]) => {
    setLang(id);
    try {
      localStorage.setItem(LANG_KEY, id);
    } catch {
      // not remembered; fine
    }
  };
  return [SDKS.find((s) => s.id === lang) ?? SDKS[0], choose];
}

export function SdkTabs({ sdk, onChoose }: { sdk: Sdk; onChoose: (id: Sdk["id"]) => void }) {
  return (
    <div className="segmented" role="tablist" aria-label="Language of the MCP server" style={{ flexWrap: "wrap", alignSelf: "flex-start" }}>
      {SDKS.map((s) => (
        <button
          key={s.id}
          type="button"
          role="tab"
          aria-selected={s.id === sdk.id}
          className={s.id === sdk.id ? "on" : ""}
          onClick={() => onChoose(s.id)}
        >
          {s.label}
        </button>
      ))}
    </div>
  );
}
