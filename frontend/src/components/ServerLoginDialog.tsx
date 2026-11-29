import { useId, useState } from 'react';
import { Alert, App, Button, Input, Modal, Space } from 'antd';
import { ExportOutlined } from '@ant-design/icons';
import { useTranslation } from 'react-i18next';
import { endpoints } from '@/api/endpoints';
import { ApiError } from '@/api/client';
import type { ServerLogin } from '@/api/types';
import type { useServerActions } from '@/hooks/use-server-actions';

export function ServerLoginDialog({ actions }: { actions: ReturnType<typeof useServerActions> }) {
  const { login } = actions;
  if (login.data?.mode !== 'paste' || !login.variables) return null;
  const name = login.variables;
  return (
    <PasteCallbackDialog
      key={login.data.url}
      server={name}
      login={login.data}
      onClose={login.reset}
      onRestart={() => login.mutate(name)}
      onRefresh={actions.refresh}
    />
  );
}

export function PasteCallbackDialog({ server, login, onClose, onRestart, onRefresh }: {
  server: string;
  login: ServerLogin;
  onClose: () => void;
  onRestart: () => void;
  onRefresh: () => void;
}) {
  const { t } = useTranslation();
  const { message } = App.useApp();
  const inputId = useId();
  const [value, setValue] = useState('');
  const [failure, setFailure] = useState('');
  const [pending, setPending] = useState<'submit' | 'cancel' | null>(null);
  const state = new URL(login.url).searchParams.get('state');
  if (!state) throw new Error('The OAuth authorization URL is missing state');
  const describe = (error: unknown) => error instanceof ApiError ? error.message : t('error.unknown');

  async function submit() {
    if (pending) return;
    const callbackUrl = value.trim();
    const redirect = new URL(login.redirectUri);
    const callback = URL.canParse(callbackUrl) ? new URL(callbackUrl) : null;
    if (!callback || callback.username || callback.password || callbackUrl.includes('#') ||
      callback.origin !== redirect.origin || callback.pathname !== redirect.pathname ||
      callback.searchParams.get('state') !== state ||
      !(callback.searchParams.get('code') || callback.searchParams.get('error'))) {
      setFailure(t('oauthPaste.invalid'));
      return;
    }
    setPending('submit');
    setFailure('');
    try {
      const { status } = await endpoints.completeServerLogin(server, callbackUrl);
      if (status === 'authorized') void message.success(t('oauthPaste.success', { server }));
      else void message.info(t('server.oauthDenied'));
      onRefresh();
      onClose();
    } catch (error) {
      setFailure(describe(error));
    } finally {
      setPending(null);
    }
  }

  async function cancel(loginState: string) {
    if (pending) return;
    setPending('cancel');
    try {
      await endpoints.cancelServerLogin(server, loginState);
    } catch (error) {
      void message.error(describe(error));
    } finally {
      onClose();
    }
  }

  return (
    <Modal
      open
      title={t('oauthPaste.title', { server })}
      closable={pending === null}
      keyboard={pending === null}
      mask={{ closable: false }}
      onCancel={() => void cancel(state)}
      onOk={() => void submit()}
      cancelText={t('form.cancel')}
      okText={t('oauthPaste.submit')}
      okButtonProps={{ disabled: !value.trim() || pending === 'cancel', loading: pending === 'submit' }}
      cancelButtonProps={{ disabled: pending === 'submit', loading: pending === 'cancel' }}
    >
      <Space orientation="vertical" size="middle" style={{ width: '100%' }}>
        <Button href={login.url} target="_blank" rel="noopener noreferrer" icon={<ExportOutlined aria-hidden />}>
          {t('oauthPaste.open')}
        </Button>
        <div>{t('oauthPaste.instructions', { url: login.redirectUri })}</div>
        <div>
          <label htmlFor={inputId}>{t('oauthPaste.label')}</label>
          <Input.TextArea
            id={inputId}
            value={value}
            autoComplete="off"
            autoCapitalize="none"
            spellCheck={false}
            disabled={pending !== null}
            rows={3}
            status={failure ? 'error' : ''}
            onChange={(event) => {
              setValue(event.target.value);
              setFailure('');
            }}
          />
        </div>
        {failure && (
          <Alert
            type="error"
            showIcon
            title={failure}
            action={<Button size="small" disabled={pending !== null} onClick={onRestart}>{t('oauthPaste.restart')}</Button>}
          />
        )}
      </Space>
    </Modal>
  );
}
