import { describe, expect, it } from 'vitest';
import { base64ToText } from './base64';
import { buildBase64Subscription, buildJsonSubscription } from './subscription';
import { type ClientRow, subscriptionClientsFromRows } from './subscription-builder';

const row: ClientRow = {
  protocol: 'vmess',
  remark: 'VMess REALITY',
  address: 'server.example.test',
  port: '443',
  credential: '11111111-2222-4333-8444-555555555555',
  method: '',
  network: 'tcp',
  security: 'reality',
  sni: 'cover.example.test',
  publicKey: ' client-public ',
  shortId: ' ab12cd ',
  fingerprint: 'firefox',
};

function vmessPreview(clients: ClientRow[]) {
  const body = base64ToText(buildBase64Subscription(subscriptionClientsFromRows(clients)));
  return JSON.parse(base64ToText(body.replace(/^vmess:\/\//, '')));
}

describe('docs Subscription Builder', () => {
  it('carries REALITY form fields into VMess links and the Xray JSON preview', () => {
    expect(vmessPreview([row])).toMatchObject({
      tls: 'reality',
      pbk: 'client-public',
      sid: 'ab12cd',
      sni: 'cover.example.test',
      fp: 'firefox',
    });
    const config = JSON.parse(buildJsonSubscription(subscriptionClientsFromRows([row])));
    expect(config.outbounds).toContainEqual(
      expect.objectContaining({
        protocol: 'vmess',
        streamSettings: expect.objectContaining({
          security: 'reality',
          realitySettings: {
            publicKey: 'client-public',
            shortId: 'ab12cd',
            serverName: 'cover.example.test',
            fingerprint: 'firefox',
          },
        }),
      }),
    );
  });

  it('omits an incomplete REALITY row while retaining valid TLS rows without REALITY fields', () => {
    const preview = vmessPreview([
      { ...row, publicKey: '  ' },
      { ...row, remark: 'TLS client', security: 'tls' },
    ]);
    expect(preview).toMatchObject({ ps: 'TLS client', tls: 'tls' });
    expect(preview).not.toHaveProperty('pbk');
    expect(preview).not.toHaveProperty('sid');
    const incomplete = subscriptionClientsFromRows([{ ...row, publicKey: '' }]);
    expect(buildBase64Subscription(incomplete)).toBe('');
    expect(buildJsonSubscription(incomplete)).toBe('');
  });

  it('defaults the fingerprint and allows an empty short ID', () => {
    expect(vmessPreview([{ ...row, shortId: '', fingerprint: '' }])).toMatchObject({
      tls: 'reality',
      sid: '',
      fp: 'chrome',
    });
  });
});
