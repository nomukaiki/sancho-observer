/**
 * Stable categorical colors: an entity keeps its slot for the whole session, so filtering
 * never repaints surviving series. Slots are taken in the palette's fixed order; past
 * eight entities, new ones fold into the neutral "other" color.
 */
const assigned = new Map<string, string>();

export const OTHER_KEY = "(other)";

export function seriesColor(namespace: string, key: string): string {
  if (key === OTHER_KEY) return "var(--series-other)";
  const id = `${namespace}\u0000${key}`;
  let c = assigned.get(id);
  if (!c) {
    const used = [...assigned.keys()].filter((k) => k.startsWith(`${namespace}\u0000`)).length;
    c = used < 8 ? `var(--series-${used + 1})` : "var(--series-other)";
    assigned.set(id, c);
  }
  return c;
}
