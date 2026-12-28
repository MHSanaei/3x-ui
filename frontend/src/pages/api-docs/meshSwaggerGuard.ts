// Never execute Mesh mutations via Swagger's response inspector: an invitation
// is a one-time secret and belongs only in the dedicated Mesh page.
const meshMutationPaths = [
  '/panel/api/tsubasaMesh/inviteRelay',
  '/panel/api/tsubasaMesh/shareTCP',
  '/panel/api/tsubasaMesh/revoke',
];

export function guardMeshSwaggerRequest<T extends { url?: unknown; method?: unknown }>(
  request: T,
  baseUrl: string,
): T {
  if (typeof request.url !== 'string') return request;
  const method = typeof request.method === 'string' ? request.method.toUpperCase() : '';
  if (method === 'GET' || method === 'HEAD' || method === 'OPTIONS') return request;
  let path: string;
  try {
    path = decodeURIComponent(new URL(request.url, baseUrl).pathname)
      .replace(/\/{2,}/g, '/')
      .replace(/\/$/, '');
  } catch {
    return request;
  }
  if (meshMutationPaths.some((suffix) => path.endsWith(suffix))) {
    throw new Error('Use the dedicated isolated Tsubasa Mesh page for mutations.');
  }
  return request;
}
