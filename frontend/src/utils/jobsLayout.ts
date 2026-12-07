// layoutRows — the auto-tiling rule of the Jobs board.
//
// Pure function: given the number of running tiles, return how many tiles go
// in each flex row. 1 → full screen, 2 → side by side, 3 → 品字型 (one wide
// tile on top, two below), 4+ → balanced rows.
//
// Exported (and side-effect free) so the rule is verifiable without mounting
// the page.

/**
 * Rows for the "auto-tile" layout.
 *
 *  1 → [1]          full screen
 *  2 → [2]          left / right
 *  3 → [1, 2]       pin-shape: one wide tile on top, two below
 *  4 → [2, 2]
 *  5 → [3, 2]
 *  6 → [3, 3]
 *  7 → [3, 2, 2]
 *  8 → [3, 3, 2]
 *  9 → [3, 3, 3]
 *  N≥10 → R = round(sqrt(N)); the first N%R rows take one extra tile.
 */
export function layoutRows(n: number): number[] {
  if (n <= 0) return [];
  if (n === 3) return [1, 2];
  const rows = Math.max(1, Math.round(Math.sqrt(n)));
  const base = Math.floor(n / rows);
  const extra = n % rows;
  const out: number[] = [];
  for (let i = 0; i < rows; i++) {
    out.push(i < extra ? base + 1 : base);
  }
  return out;
}

/**
 * Rows for the "even grid" layout: as square as possible
 * (cols = ceil(sqrt(N))), last row takes the remainder.
 */
export function layoutEven(n: number): number[] {
  if (n <= 0) return [];
  const cols = Math.max(1, Math.ceil(Math.sqrt(n)));
  const out: number[] = [];
  let left = n;
  while (left > 0) {
    const take = Math.min(cols, left);
    out.push(take);
    left -= take;
  }
  return out;
}

/**
 * Split `items` into rows of the given sizes (the last row keeps whatever is
 * left, so a caller that passes sizes summing to items.length gets an exact
 * partition).
 */
export function chunkByRows<T>(items: T[], rows: number[]): T[][] {
  const out: T[][] = [];
  let i = 0;
  for (const size of rows) {
    if (i >= items.length) break;
    out.push(items.slice(i, i + size));
    i += size;
  }
  if (i < items.length) out.push(items.slice(i));
  return out;
}
