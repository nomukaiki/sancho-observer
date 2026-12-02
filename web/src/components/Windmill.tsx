const SAIL_ANGLES = [45, 135, 225, 315];

/** The Sancho windmill. Colors come from the --mill-* tokens so it adapts to light and dark. */
export function Windmill({ size = 28, spin = false }: { size?: number; spin?: boolean }) {
  return (
    <svg className={`mill${spin ? " spin" : ""}`} width={size} height={size} viewBox="0 0 64 64" aria-hidden="true">
      <path d="M24.5 60 L27.5 31 H36.5 L39.5 60 Z" fill="var(--mill-wall)" stroke="var(--mill-ink)" strokeWidth="2" strokeLinejoin="round" />
      <path d="M27 50 H37" stroke="var(--mill-sail)" strokeWidth="1.6" />
      <path d="M25.5 31.5 L32 21 L38.5 31.5 Z" fill="var(--mill-roof)" stroke="var(--mill-ink)" strokeWidth="2" strokeLinejoin="round" />
      <path d="M29.5 60 V54.5 a2.5 2.5 0 0 1 5 0 V60" fill="var(--mill-ink)" />
      <rect x="31" y="38.5" width="2" height="3.5" rx="1" fill="var(--mill-ink)" />
      <g className="sails">
        {SAIL_ANGLES.map((a) => (
          <g key={a} transform={`rotate(${a} 32 26)`}>
            <path d="M33.5 24 V3 H39.5 V24 Z" fill="var(--mill-sail)" stroke="var(--mill-ink)" strokeWidth="1.6" strokeLinejoin="round" />
            <path d="M36.5 4.5 V22.5 M34.5 8.5 H38.5 M34.5 13 H38.5 M34.5 17.5 H38.5" stroke="var(--mill-wall)" strokeWidth="1" strokeLinecap="round" fill="none" />
          </g>
        ))}
      </g>
      <circle cx="32" cy="26" r="4.8" fill="var(--mill-wall)" stroke="var(--mill-ink)" strokeWidth="2" />
      <circle cx="32" cy="26" r="2.6" fill="var(--mill-sail)" />
      <circle cx="32" cy="26" r="1.2" fill="var(--mill-ink)" />
    </svg>
  );
}
