/**
 * Russian self-employed (НПД / ФНС «Мой налог») 4% tax coverage helpers.
 * Mirrors backend/internal/money/money.go (`GrossUpNPDTaxRubles`) bit-for-bit
 * using exact kopeck integer math: ceil(kopecks / 96).
 */

export const NPD_TAX_RATE_PERCENT = 4;

/** Applies a percentage discount and rounds half-up to whole rubles (matching backend). */
export function discountedNetRubles(baseRubles: number, discountPercent: number): number {
  if (!Number.isFinite(baseRubles) || baseRubles <= 0) return 0;
  if (discountPercent <= 0) return Math.round(baseRubles);
  if (discountPercent >= 100) return 0;
  return Math.round(baseRubles * (1 - discountPercent / 100));
}

/**
 * Computes ceil(net / 0.96) rounded up to 1 RUB so that after paying 4% NPD tax,
 * at least the target net price remains.
 */
export function grossUpNpdTax(netRubles: number): number {
  if (!Number.isFinite(netRubles) || netRubles <= 0) return 0;
  const kopecks = Math.round(netRubles * 100);
  if (kopecks <= 0) return 0;
  return Math.floor((kopecks + 95) / 96);
}

/** Returns the NPD 4% tax surcharge included in the gross payable price. */
export function npdTaxAmount(netRubles: number): number {
  if (!Number.isFinite(netRubles) || netRubles <= 0) return 0;
  return Math.max(0, Math.round((grossUpNpdTax(netRubles) - netRubles) * 100) / 100);
}
