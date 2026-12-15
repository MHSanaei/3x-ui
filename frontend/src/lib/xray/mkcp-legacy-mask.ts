// Share-link mKCP headerType values and the mkcp-legacy mask header each one stands for.
export const KCP_HEADER_TYPE_TO_MASK: Record<string, string> = {
  dns: 'dns',
  dtls: 'dtls',
  srtp: 'srtp',
  utp: 'utp',
  'wechat-video': 'wechat',
  wireguard: 'wireguard',
};
