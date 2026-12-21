export const PAGE_SIZE_OPTIONS = [20, 100, 500, 1000, 2000] as const;

export function clampPage(page: number, total: number, pageSize: number) {
  return Math.max(1, Math.min(page, Math.ceil(total / pageSize)));
}
