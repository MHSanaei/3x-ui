import { HttpUtil } from '@/utils';

export const supportsPasskeys =
  window.isSecureContext &&
  typeof PublicKeyCredential !== 'undefined' &&
  typeof PublicKeyCredential.parseCreationOptionsFromJSON === 'function' &&
  typeof PublicKeyCredential.parseRequestOptionsFromJSON === 'function' &&
  typeof PublicKeyCredential.prototype.toJSON === 'function';

const json = { headers: { 'Content-Type': 'application/json' } };

export async function registerPasskey(fields: {
  name: string;
  password: string;
  twoFactorCode: string;
}) {
  const start = await HttpUtil.post<PublicKeyCredentialCreationOptionsJSON>(
    '/passkeys/register',
    fields,
  );
  if (!start.success || !start.obj) return false;
  const publicKey = PublicKeyCredential.parseCreationOptionsFromJSON(start.obj);
  const key = await navigator.credentials.create({ publicKey });
  return (
    key instanceof PublicKeyCredential &&
    (await HttpUtil.post('/passkeys/save', key.toJSON(), json)).success
  );
}

export async function signInWithPasskey() {
  const start = await HttpUtil.post<PublicKeyCredentialRequestOptionsJSON>('/passkeys/login');
  if (!start.success || !start.obj) return false;
  const publicKey = PublicKeyCredential.parseRequestOptionsFromJSON(start.obj);
  const key = await navigator.credentials.get({ publicKey });
  return (
    key instanceof PublicKeyCredential &&
    (await HttpUtil.post('/passkeys/verify', key.toJSON(), json)).success
  );
}
