import { expect, it } from 'vitest';
import { useState } from 'react';
import { screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { renderWithProviders } from '@/test/harness';
import { ServerForm } from './ServerForm';
import { useServerActions } from '@/hooks/use-server-actions';
import type { ServerState, ServerView } from '@/api/types';
import { ServerConnectionActions } from './ServerConnectionActions';
import { PasteCallbackDialog } from './ServerLoginDialog';
import { defaultOAuthRedirect } from '@/lib/oauth-redirect';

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
  const redirectUri = 'http://[::1]:4567/oauth/return';
  await user.type(screen.getByLabelText('授权服务器标识（issuer）'), issuer);
  await user.type(screen.getByLabelText('客户端 ID'), 'registered');
  const callback = screen.getByLabelText('回调地址');
  expect(callback).toHaveValue('');
  expect(callback).toHaveAttribute('placeholder', defaultOAuthRedirect(window.location.origin));
  await user.click(callback);
  await user.paste(redirectUri);

  await user.click(screen.getByTitle('JSON'));
  const json = screen.getByRole<HTMLTextAreaElement>('textbox');
  expect(JSON.parse(json.value).oauth).toEqual({ issuer, clientId: 'registered', redirectUri });

  await user.clear(json);
  await user.paste(JSON.stringify({
    url: 'https://tools.example.com/mcp',
    oauth: { issuer, clientId: 'updated', clientSecret: '[redacted]', redirectUri },
  }));
  await user.click(screen.getByTitle('表单'));
  expect(screen.getByLabelText('客户端 ID')).toHaveValue('updated');
  expect(screen.getByLabelText('客户端密钥（可选）')).toHaveValue('[redacted]');
  expect(screen.getByLabelText('回调地址')).toHaveValue(redirectUri);

  await user.click(screen.getByTitle('自动注册'));
  await user.click(screen.getByTitle('JSON'));
  expect(JSON.parse(screen.getByRole<HTMLTextAreaElement>('textbox').value).oauth).toEqual({});
});

it('keeps the console open for manual callbacks and lets the operator correct or restart a mismatched login', async () => {
  const user = userEvent.setup();
  const redirectUri = 'http://127.0.0.1:7788/api/oauth/callback';
  const url = 'https://accounts.example.com/authorize?state=first';
  function Dialog() {
    const [authorization, setAuthorization] = useState(url);
    return <PasteCallbackDialog
      key={authorization} server="workspace" login={{ mode: 'paste', redirectUri, url: authorization }}
      onClose={() => {}} onRestart={() => setAuthorization('https://accounts.example.com/authorize?state=second')} onRefresh={() => {}}
    />;
  }
  renderWithProviders(<Dialog />);
  expect(screen.getByRole('dialog', { name: '授权 workspace' })).toBeInTheDocument();
  const open = screen.getByRole('link', { name: '在新标签页打开授权页面' });
  expect(open).toHaveAttribute('href', url);
  expect(open).toHaveAttribute('target', '_blank');
  expect(open).toHaveAttribute('rel', 'noopener noreferrer');
  expect(screen.getByText(/即使回调页面无法打开/)).toHaveTextContent(redirectUri);
  const submit = screen.getByRole('button', { name: '提交授权结果' });
  expect(submit).toBeDisabled();
  const callback = screen.getByLabelText('完整回调地址');
  for (const invalid of [
    `${redirectUri}?state=another&code=result`,
    'http://127.0.0.1:7788/other?state=first&code=result',
    `${redirectUri}?state=first`,
  ]) {
    await user.clear(callback);
    await user.click(callback);
    await user.paste(invalid);
    await user.click(submit);
    expect(screen.getByText(/请粘贴本次授权完成后的完整回调地址/)).toBeInTheDocument();
  }
  await user.click(screen.getByRole('button', { name: '重新开始授权' }));
  expect(screen.getByRole('link', { name: '在新标签页打开授权页面' })).toHaveAttribute('href', 'https://accounts.example.com/authorize?state=second');
  expect(screen.getByLabelText('完整回调地址')).toHaveValue('');
});
