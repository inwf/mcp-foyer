import { expect, it } from 'vitest';
import { screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { renderWithProviders } from '@/test/harness';
import { ServerForm } from './ServerForm';
import { useServerActions } from '@/hooks/use-server-actions';
import type { ServerState, ServerView } from '@/api/types';
import { ServerConnectionActions } from './ServerConnectionActions';

function Controls({ state, authorized, compact }: { state: ServerState; authorized: boolean; compact: boolean }) {
  const server: ServerView = {
    name: 'workspace',
    config: { transport: 'streamable-http', url: 'https://tools.example.com/mcp', enabled: true, timeout: '30s', oauth: {} },
    status: {
      name: 'workspace', state, toolCount: 0, resourceCount: 0,
      hasTools: true, hasResources: false, hasPrompts: false, hasLogging: false,
    },
    authorized,
    exposedCount: 0,
  };
  return <ServerConnectionActions server={server} actions={useServerActions()} compact={compact} />;
}

it.each([true, false])('allows anonymous connection and later authorization in compact mode %s', (compact) => {
  renderWithProviders(<Controls state="disconnected" authorized={false} compact={compact} />);
  expect(screen.getByRole('button', { name: '连接' })).toBeEnabled();
  expect(screen.getByRole('button', { name: '登录并授权' })).toBeEnabled();
});

it.each([
  { authorized: false, action: '登录并授权' },
  { authorized: true, action: '重新授权' },
])('offers $action while a tool server is connected', ({ authorized, action }) => {
  renderWithProviders(<Controls state="connected" authorized={authorized} compact />);
  expect(screen.getByRole('button', { name: action })).toBeEnabled();
  expect(screen.getByRole('button', { name: '断开' })).toBeEnabled();
});

it('keeps the registered client across form and JSON edits and clears it for automatic registration', async () => {
  const user = userEvent.setup();
  renderWithProviders(<ServerForm open onClose={() => {}} />);
  await user.click(screen.getByTitle('streamable-http'));
  await user.click(screen.getByTitle('使用已有客户端'));

  const issuer = 'https://accounts.example.com';
  await user.type(screen.getByLabelText('授权服务器标识（issuer）'), issuer);
  await user.type(screen.getByLabelText('客户端 ID'), 'registered');
  expect(screen.getByLabelText('回调地址')).toHaveValue(`${window.location.origin}/api/oauth/callback`);

  await user.click(screen.getByTitle('JSON'));
  const json = screen.getByRole<HTMLTextAreaElement>('textbox');
  expect(JSON.parse(json.value).oauth).toEqual({ issuer, clientId: 'registered' });

  await user.clear(json);
  await user.paste(JSON.stringify({
    url: 'https://tools.example.com/mcp',
    oauth: { issuer, clientId: 'updated', clientSecret: '[redacted]' },
  }));
  await user.click(screen.getByTitle('表单'));
  expect(screen.getByLabelText('客户端 ID')).toHaveValue('updated');
  expect(screen.getByLabelText('客户端密钥（可选）')).toHaveValue('[redacted]');

  await user.click(screen.getByTitle('自动注册'));
  await user.click(screen.getByTitle('JSON'));
  expect(JSON.parse(screen.getByRole<HTMLTextAreaElement>('textbox').value).oauth).toEqual({});
});
