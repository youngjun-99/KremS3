// Pure rules for console uploads (single PUT /api/object per file).

/** PUT /api/object accepts at most 5 GiB; bigger files need multipart (aws s3 cp). */
export const MAX_PUT_BYTES = 5 * 1024 ** 3;

/** Parallel PUTs per browser tab. */
export const UPLOAD_CONCURRENCY = 2;

export type UploadRejection = "too_large";

export function checkUpload(size: number): UploadRejection | null {
  return size > MAX_PUT_BYTES ? "too_large" : null;
}

/** Object key for a file dropped into the folder `prefix`. */
export function uploadKey(prefix: string, fileName: string): string {
  return prefix + fileName;
}

/** Keys that would overwrite an object already shown in the listing. */
export function overwrites(keys: string[], existing: Iterable<string>): string[] {
  const have = new Set(existing);
  return keys.filter((k) => have.has(k));
}

/** 0–1 progress over a set of uploads (bytes-weighted). */
export function totalProgress(items: { size: number; loaded: number }[]): number {
  const size = items.reduce((a, i) => a + i.size, 0);
  if (size === 0) return items.length ? 1 : 0;
  const loaded = items.reduce((a, i) => a + Math.min(i.loaded, i.size), 0);
  return loaded / size;
}
