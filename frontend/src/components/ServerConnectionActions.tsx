import type { ReactNode } from 'react';
import { useTranslation } from 'react-i18next';
import { Button, type ButtonProps } from 'antd';
import { LoginOutlined, PlayCircleOutlined, ReloadOutlined, StopOutlined } from '@ant-design/icons';
import { serverAvailable, type ServerView } from '@/api/types';
import type { useServerActions } from '@/hooks/use-server-actions';
import { IconButton } from './IconButton';

function Action({ label, icon, iconOnly, ...props }: ButtonProps & {
  label: string;
  icon: ReactNode;
  iconOnly: boolean;
}) {
  if (iconOnly) return <IconButton {...props} type="text" label={label} icon={icon} />;
  return <Button {...props} icon={icon}>{label}</Button>;
}

export function ServerConnectionActions({ server, actions, compact = false }: {
  server: ServerView;
  actions: ReturnType<typeof useServerActions>;
  compact?: boolean;
}) {
  const { t } = useTranslation();
  const { connect, disconnect, login, forgetAuthorization } = actions;
  const live = serverAvailable(server.status.state);
  const connecting = connect.isPending && connect.variables === server.name;
  const disconnecting = disconnect.isPending && disconnect.variables === server.name;
  const size = compact ? 'small' : 'middle';

  return (
    <>
      <Action
        label={t(live ? 'servers.reconnect' : 'servers.connect')}
        icon={live ? <ReloadOutlined aria-hidden /> : <PlayCircleOutlined aria-hidden />}
        iconOnly={compact && live}
        type={live || compact ? 'default' : 'primary'}
        size={size}
        loading={connecting}
        disabled={disconnecting}
        onClick={() => connect.mutate(server.name)}
      />
      {live && (
        <Action
          label={t('servers.disconnect')}
          icon={<StopOutlined aria-hidden />}
          iconOnly={compact}
          size={size}
          loading={disconnecting}
          disabled={connecting}
          onClick={() => disconnect.mutate(server.name)}
        />
      )}
      {server.config.oauth && (
        <Action
          label={t(server.authorized ? 'server.oauthRenew' : 'server.oauthLogin')}
          icon={<LoginOutlined aria-hidden />}
          iconOnly={compact}
          size={size}
          loading={login.isPending && login.variables === server.name}
          disabled={login.isPending || (forgetAuthorization.isPending && forgetAuthorization.variables === server.name)}
          onClick={() => login.mutate(server.name)}
        />
      )}
    </>
  );
}
