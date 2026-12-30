import { describe, it, expect } from 'vitest';

import {
  detectPanelChannel,
  formatPanelVersion,
  isNodePanelUpdateAvailable,
  isPanelUpdateAvailable,
  supportsExplicitUpdateChannel,
} from '@/lib/panel-version';

// Parity with web/service/panel.go isNewerVersion.
describe('isPanelUpdateAvailable', () => {
  it('flags a strictly newer latest', () => {
    expect(isPanelUpdateAvailable('2.6.5', '2.6.4')).toBe(true);
    expect(isPanelUpdateAvailable('v2.7.0', 'v2.6.9')).toBe(true);
    expect(isPanelUpdateAvailable('3.0.0', '2.9.9')).toBe(true);
  });

  it('returns false when equal or the node is ahead', () => {
    expect(isPanelUpdateAvailable('2.6.4', '2.6.4')).toBe(false);
    expect(isPanelUpdateAvailable('v2.6.4', '2.6.4')).toBe(false);
    expect(isPanelUpdateAvailable('2.6.4', '2.6.5')).toBe(false);
  });

  it('never flags when a version is unknown', () => {
    expect(isPanelUpdateAvailable('', '2.6.4')).toBe(false);
    expect(isPanelUpdateAvailable('2.6.5', '')).toBe(false);
  });

  it('falls back to string inequality for non-semver tags', () => {
    expect(isPanelUpdateAvailable('nightly-2', 'nightly-1')).toBe(true);
    expect(isPanelUpdateAvailable('nightly-1', 'nightly-1')).toBe(false);
  });

  it('compares dev builds by commit and never across channels', () => {
    expect(isPanelUpdateAvailable('dev+1a2b3c4d', 'dev+0f0f0f0f')).toBe(true);
    expect(isPanelUpdateAvailable('dev+1a2b3c4d', 'dev+1a2b3c4d')).toBe(false);
    expect(isPanelUpdateAvailable('v3.5.0', 'dev+1a2b3c4d')).toBe(false);
    expect(isPanelUpdateAvailable('dev+1a2b3c4d', '3.5.0')).toBe(false);
  });
});

describe('formatPanelVersion', () => {
  it('adds a single v prefix to bare semantic versions', () => {
    expect(formatPanelVersion('3.4.0')).toBe('v3.4.0');
    expect(formatPanelVersion('2.6.5')).toBe('v2.6.5');
  });

  it('does not double up the v on already-prefixed tags', () => {
    expect(formatPanelVersion('v3.4.0')).toBe('v3.4.0');
    expect(formatPanelVersion('V3.4.0')).toBe('v3.4.0');
  });

  it('shows dev builds verbatim without a v prefix', () => {
    expect(formatPanelVersion('dev+1a2b3c4d')).toBe('dev+1a2b3c4d');
    expect(formatPanelVersion('dev')).toBe('dev');
  });

  it('returns empty for blank input and leaves unknown markers untouched', () => {
    expect(formatPanelVersion('')).toBe('');
    expect(formatPanelVersion(undefined)).toBe('');
    expect(formatPanelVersion('?')).toBe('?');
  });
});

describe('detectPanelChannel, supportsExplicitUpdateChannel and isNodePanelUpdateAvailable', () => {
  it('classifies official stable releases, dev commits, and unknown labels with Go parity', () => {
    expect(detectPanelChannel('v3.12.0')).toBe('stable');
    expect(detectPanelChannel('3.4.1')).toBe('stable');
    expect(detectPanelChannel('dev+1a2b3c4d')).toBe('dev');
    expect(detectPanelChannel('dev+1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b')).toBe('dev');
    expect(detectPanelChannel('')).toBe('unknown');
    expect(detectPanelChannel('dev')).toBe('unknown');
    expect(detectPanelChannel('dev+ 1a2b3c4d')).toBe('unknown');
    expect(detectPanelChannel('dev+123')).toBe('unknown');
    expect(detectPanelChannel('dev+nothex!')).toBe('unknown');
    expect(detectPanelChannel('nightly-1')).toBe('unknown');
    expect(detectPanelChannel('3.12.0-custom')).toBe('unknown');
    expect(detectPanelChannel('2147483648.0.0')).toBe('unknown');
  });

  it('enforces the v3.4.1 explicit channel floor and excludes ambiguous historic 3.4.0', () => {
    expect(supportsExplicitUpdateChannel('3.4.1')).toBe(true);
    expect(supportsExplicitUpdateChannel('v3.12.0')).toBe(true);
    expect(supportsExplicitUpdateChannel('dev+1a2b3c4d')).toBe(true);
    expect(supportsExplicitUpdateChannel('3.4.0')).toBe(false);
    expect(supportsExplicitUpdateChannel('3.3.1')).toBe(false);
    expect(supportsExplicitUpdateChannel('custom-1.0')).toBe(false);
    expect(supportsExplicitUpdateChannel('')).toBe(false);
  });

  it('compares each node only against its own channel and never flags ahead or unsupported nodes', () => {
    const both = { stable: 'v3.14.0', dev: 'dev+22222222' };
    expect(isNodePanelUpdateAvailable(both, '3.13.0')).toBe(true);
    expect(isNodePanelUpdateAvailable(both, 'v3.14.0')).toBe(false);
    expect(isNodePanelUpdateAvailable(both, '3.15.0')).toBe(false);
    expect(isNodePanelUpdateAvailable(both, '3.4.0')).toBe(false);
    expect(isNodePanelUpdateAvailable(both, '3.3.1')).toBe(false);
    expect(isNodePanelUpdateAvailable(both, 'dev+11111111')).toBe(true);
    expect(isNodePanelUpdateAvailable(both, 'dev+22222222')).toBe(false);
    expect(isNodePanelUpdateAvailable(both, 'dev+22222222deadbeef')).toBe(false);
    expect(isNodePanelUpdateAvailable(both, 'custom-fork-1.0')).toBe(false);
    expect(isNodePanelUpdateAvailable(both, '')).toBe(false);
  });

  it('isolates missing channel metadata without falling back across channels', () => {
    expect(isNodePanelUpdateAvailable({ stable: 'v3.14.0' }, '3.13.0')).toBe(true);
    expect(isNodePanelUpdateAvailable({ stable: 'v3.14.0' }, 'dev+11111111')).toBe(false);
    expect(isNodePanelUpdateAvailable({ dev: 'dev+22222222' }, 'dev+11111111')).toBe(true);
    expect(isNodePanelUpdateAvailable({ dev: 'dev+22222222' }, '3.13.0')).toBe(false);
  });
});
