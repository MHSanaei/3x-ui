import { describe, expect, it } from 'vitest';
import { guardMeshSwaggerRequest } from '@/pages/api-docs/meshSwaggerGuard';

const base = 'https://panel.example.test/custom/panel/api-docs';

describe('Swagger Mesh mutations', () => {
  it.each(['inviteRelay', 'shareTCP', 'revoke'])(
    'blocks %s mutations before execution with custom base path',
    (operation) => {
      expect(() =>
        guardMeshSwaggerRequest(
          { url: '/custom/panel/api/tsubasaMesh/' + operation, method: 'post' },
          base,
        ),
      ).toThrow('dedicated isolated Tsubasa Mesh page');
    },
  );

  it('blocks normalized encoded path, query, and trailing slash', () => {
    expect(() =>
      guardMeshSwaggerRequest(
        { url: '/custom/panel/api/tsubasaMesh/%73hareTCP/?a=b', method: 'POST' },
        base,
      ),
    ).toThrow();
  });

  it('does not interfere with read-only Mesh status or ordinary mutations', () => {
    for (const request of [
      { url: '/custom/panel/api/tsubasaMesh/status', method: 'GET' },
      { url: '/custom/panel/api/openapi.json', method: 'GET' },
      { url: '/custom/panel/api/inbounds/add', method: 'POST' },
    ]) {
      expect(guardMeshSwaggerRequest(request, base)).toBe(request);
    }
  });
});
