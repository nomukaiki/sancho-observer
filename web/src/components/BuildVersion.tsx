import { useEffect, useState } from "react";

// The deployed version, from the monitor's /healthz (pkg/httpserver), shown at the foot of every
// page in a low-contrast color: just the version string, nothing else. The full commit is in
// the tooltip. Renders nothing until (and unless) the monitor answers.
export function BuildVersion() {
  const [build, setBuild] = useState<{ version: string; commit?: string }>();
  useEffect(() => {
    let live = true;
    fetch("/api/healthz", { cache: "no-store" })
      .then((r) => (r.ok ? r.json() : undefined))
      .then((b) => {
        if (live && b && typeof b.version === "string" && b.version) setBuild(b);
      })
      .catch(() => {});
    return () => {
      live = false;
    };
  }, []);
  if (!build) return null;
  return (
    <footer className="build-version" title={build.commit || undefined}>
      {build.version}
    </footer>
  );
}
