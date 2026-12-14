// Client-side cookie utilities.
// These functions manage cookies in the browser only.
// Server actions handle cookie updates on the server side.

function writeClientCookie(serializedCookie: string) {
  // biome-ignore lint/suspicious/noDocumentCookie: This project still uses document.cookie for broad browser support.
  document.cookie = serializedCookie;
}

export function setClientCookie(key: string, value: string, days = 7) {
  const expires = new Date(Date.now() + days * 864e5).toUTCString();
  // 必须编码：值里出现 `;`、`,`、空格会截断本 cookie 并「注入」额外属性
  // （如 value 带 `; path=/admin` 会改写作用域），且写读两端不对称会读回脏值。
  writeClientCookie(`${key}=${encodeURIComponent(value)}; expires=${expires}; path=/`);
}

export function getClientCookie(key: string) {
  const prefix = `${key}=`;
  const row = document.cookie
    .split(";")
    .map((part) => part.trim())
    .find((part) => part.startsWith(prefix));
  if (!row) return undefined;
  // 只按【第一个】等号切分：值本身含 `=`（Base64/URL 参数）时 split("=")[1] 会截断。
  const raw = row.slice(prefix.length);
  try {
    return decodeURIComponent(raw);
  } catch {
    // 非本模块写入的历史 cookie（未经编码）可能不是合法百分号转义：原样返回，
    // 而不是让一次读取把整个调用方抛进异常。
    return raw;
  }
}

export function deleteClientCookie(key: string) {
  writeClientCookie(`${key}=; expires=Thu, 01 Jan 1970 00:00:00 UTC; path=/`);
}
