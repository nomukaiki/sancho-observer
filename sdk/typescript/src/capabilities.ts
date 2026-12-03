/** Maximum capability keys sent per event (collector limit). */
export const MAX_CAPABILITY_KEYS = 64;
const MAX_CAPABILITY_KEY_BYTES = 128;

/**
 * The compact form of a client's capabilities object (ADR 0015): every top-level key, plus
 * `parent.child` for each key of an object value, sorted. Keys whose value is `null`,
 * `undefined` or `false` are left out; values are never sent.
 *
 * `{ elicitation: { form: {} }, extensions: { 'io.modelcontextprotocol/ui': {...} } }` →
 * `['elicitation', 'elicitation.form', 'extensions', 'extensions.io.modelcontextprotocol/ui']`
 */
export function capabilityKeys(capabilities: Record<string, unknown>): string[] {
  const keys = new Set<string>();
  for (const [k, v] of Object.entries(capabilities)) {
    if (!present(v)) continue;
    add(keys, k);
    if (isObject(v)) {
      for (const [sub, sv] of Object.entries(v)) if (present(sv)) add(keys, `${k}.${sub}`);
    }
  }
  return [...keys].sort().slice(0, MAX_CAPABILITY_KEYS);
}

function add(keys: Set<string>, k: string): void {
  if (k && Buffer.byteLength(k, 'utf8') <= MAX_CAPABILITY_KEY_BYTES) keys.add(k);
}

function present(v: unknown): boolean {
  return v !== undefined && v !== null && v !== false;
}

function isObject(v: unknown): v is Record<string, unknown> {
  return !!v && typeof v === 'object' && !Array.isArray(v);
}
