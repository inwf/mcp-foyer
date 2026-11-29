import { expect, it } from 'vitest';
import { defaultOAuthRedirect, isLoopbackRedirect } from './oauth-redirect';

it.each([
  ['https://foyer.example.com', 'https://foyer.example.com'],
  ['http://localhost:4096', 'http://localhost:4096'],
  ['http://127.2.3.4:4096', 'http://127.2.3.4:4096'],
  ['http://[0:0:0:0:0:0:0:1]:4096', 'http://[::1]:4096'],
  ['http://[::ffff:127.0.0.1]:4096', 'http://[::ffff:7f00:1]:4096'],
  ['http://foyer.example.com:4096', 'http://127.0.0.1:7788'],
  ['http://192.168.2.3:4096', 'http://127.0.0.1:7788'],
  ['http://127.0.0.1.example.com:4096', 'http://127.0.0.1:7788'],
])('shows the default callback for a console opened at %s', (origin, callbackOrigin) => {
  expect(defaultOAuthRedirect(origin)).toBe(`${callbackOrigin}/api/oauth/callback`);
});

it.each([
  ['http://127.0.0.1:7788', true],
  ['http://[::1]:4567/return', true],
  ['http://localhost/login', true],
  ['http://example.com/return', false],
  ['https://localhost/return', false],
  ['http:localhost/return', false],
  ['http://user:password@localhost/return', false],
  ['http://localhost/return?state=value', false],
  ['http://localhost/return#', false],
  ['http://localhost:0/return', false],
  ['/return', false],
])('validates the registered loopback callback %s', (callback, expected) => {
  expect(isLoopbackRedirect(callback)).toBe(expected);
});
