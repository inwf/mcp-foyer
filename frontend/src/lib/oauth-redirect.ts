function isLoopback(hostname: string): boolean {
  // URL normalises IP addresses, including expanded IPv6 spellings.
  return hostname === 'localhost' || hostname === '[::1]' ||
    /^127\.\d+\.\d+\.\d+$/.test(hostname) ||
    /^\[::ffff:7f[0-9a-f]{2}:[0-9a-f]{1,4}\]$/.test(hostname);
}

export function defaultOAuthRedirect(origin: string): string {
  const url = new URL(origin);
  return url.protocol === 'http:' && !isLoopback(url.hostname)
    ? 'http://127.0.0.1:7788/api/oauth/callback'
    : new URL('/api/oauth/callback', url).href;
}

export function isLoopbackRedirect(value: string): boolean {
  if (!/^http:\/\//i.test(value) || !URL.canParse(value)) return false;
  const url = new URL(value);
  return isLoopback(url.hostname) && url.port !== '0' &&
    !url.username && !url.password && !value.includes('?') && !value.includes('#');
}
