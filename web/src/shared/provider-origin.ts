export function providerOrigin(value: unknown): string | undefined {
  if (typeof value !== 'string') return undefined
  try {
    const url = new URL(value)
    if ((url.protocol !== 'http:' && url.protocol !== 'https:') || !url.hostname || url.username || url.password) return undefined
    return url.origin
  } catch { return undefined }
}

export function providerOriginsDiffer(left: unknown, right: unknown): boolean {
  const leftOrigin = providerOrigin(left)
  const rightOrigin = providerOrigin(right)
  if (!leftOrigin || !rightOrigin) {
    const leftValue = typeof left === 'string' ? left.trim() : ''
    const rightValue = typeof right === 'string' ? right.trim() : ''
    return leftValue !== rightValue
  }
  return leftOrigin !== rightOrigin
}
