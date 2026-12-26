/** Console password policy: at least 8 characters, at most 72 bytes (bcrypt's limit). */
export const MIN_PASSWORD_LENGTH = 8;
export const MAX_PASSWORD_BYTES = 72;

export function validConsolePassword(value: string): boolean {
  return [...value].length >= MIN_PASSWORD_LENGTH && new TextEncoder().encode(value).length <= MAX_PASSWORD_BYTES;
}
