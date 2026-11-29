import assert from 'node:assert/strict';
import { generateKeyPairSync, randomBytes } from 'node:crypto';
import { once } from 'node:events';
import { createServer } from 'node:http';
import { createRequire } from 'node:module';
import { resolve } from 'node:path';
import { pathToFileURL } from 'node:url';

// Install oidc-provider@9 in the directory passed to -oauth-provider-dir.
// Its HTTP endpoints own client registration, PKCE, grants and token rotation.
const [directory, resource, redirect] = process.argv.slice(2);
const require = createRequire(resolve(directory, 'package.json'));
const { Provider, errors } = await import(pathToFileURL(require.resolve('oidc-provider')));
const server = createServer();
server.listen(0, '127.0.0.1');
await once(server, 'listening');
const issuer = 'http://127.0.0.1:' + server.address().port;
const key = generateKeyPairSync('rsa', { modulusLength: 2048 }).privateKey.export({ format: 'jwk' });
const accounts = ['owner', 'second'];
const credentials = new Map(accounts.map(id => {
  const authorization = 'Basic ' + Buffer.from(id + ':' + id + '-password').toString('base64');
  return [authorization, id];
}));
const provider = new Provider(issuer, {
  jwks: { keys: [{ ...key, use: 'sig', alg: 'RS256' }] },
  cookies: { keys: [randomBytes(32).toString('hex')] },
  clients: ['resource', 'registered'].map(id => ({
    client_id: id, client_secret: id + '-password', application_type: 'native',
    redirect_uris: [redirect], response_types: ['code'], grant_types: ['authorization_code', 'refresh_token'],
    token_endpoint_auth_method: 'client_secret_basic',
  })),
  features: {
    devInteractions: { enabled: false },
    registration: { enabled: true },
    introspection: { enabled: true, allowedPolicy: (_ctx, client) => client.clientId === 'resource' },
    resourceIndicators: {
      enabled: true,
      getResourceServerInfo: (_ctx, indicator) => {
        if (indicator !== resource) throw new errors.InvalidTarget();
        return { scope: 'tools extra', audience: resource, accessTokenTTL: 14 };
      },
    },
  },
  issueRefreshToken: (_ctx, client) => client.grantTypeAllowed('refresh_token'),
  rotateRefreshToken: true,
  findAccount: (_ctx, sub) => accounts.includes(sub) ? { accountId: sub, claims: () => ({ sub }) } : undefined,
});
provider.on('grant.success', ctx => {
  const { grant_type, resource: requested } = ctx.oidc.params;
  if (grant_type === 'refresh_token' || grant_type === 'authorization_code') {
    assert.equal(requested, resource, 'the token request must name its MCP resource');
    if (ctx.body.refresh_token) {
      ctx.body.refresh_token_expires_in = ctx.oidc.entities.RefreshToken.remainingTTL;
    }
  }
});

async function interact(req, res) {
  const interaction = await provider.interactionDetails(req, res);
  const accountId = credentials.get(req.headers.authorization);
  if (req.method !== 'POST' || !accountId) {
    res.writeHead(401, { 'WWW-Authenticate': 'Basic realm="Upstream account"' });
    res.end(interaction.prompt.name);
    return;
  }
  if (interaction.prompt.name === 'login') {
    await provider.interactionFinished(req, res, { login: { accountId } }, { mergeWithLastSubmission: false });
    return;
  }
  assert.equal(interaction.prompt.name, 'consent');
  assert.equal(interaction.session.accountId, accountId);
  if (new URL(req.url, issuer).searchParams.get('decision') === 'deny') {
    await provider.interactionFinished(req, res, { error: 'access_denied' }, { mergeWithLastSubmission: false });
    return;
  }
  const grant = interaction.grantId ? await provider.Grant.find(interaction.grantId)
    : new provider.Grant({ accountId, clientId: interaction.params.client_id });
  const details = interaction.prompt.details;
  if (details.missingOIDCScope) grant.addOIDCScope(details.missingOIDCScope.join(' '));
  for (const [indicator, scopes] of Object.entries(details.missingResourceScopes ?? {})) {
    grant.addResourceScope(indicator, scopes.join(' '));
  }
  await provider.interactionFinished(req, res, { consent: { grantId: await grant.save() } }, { mergeWithLastSubmission: true });
}

const handle = provider.callback();
server.on('request', (req, res) => {
  if (new URL(req.url, issuer).pathname.startsWith('/interaction/')) {
    void interact(req, res).catch(error => {
      console.error(error.message);
      res.writeHead(500).end();
    });
  } else {
    handle(req, res);
  }
});
console.log(issuer);
