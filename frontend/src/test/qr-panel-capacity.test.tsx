import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import QrPanel from '@/pages/inbounds/qr/QrPanel';

// Error level L at version 40 holds 2953 bytes. A long split-tunnel AllowedIPs
// list (#7343, #7072) pushes a .conf past that, and the panel must say so.
const TOO_LONG = /Too long to display as a QR code/;

describe('QrPanel capacity', () => {
  it('renders the QR at exactly the version-40 byte limit', () => {
    const { container } = render(<QrPanel value={'a'.repeat(2953)} />);
    expect(container.querySelector('.qr-code svg')).not.toBeNull();
    expect(screen.queryByText(TOO_LONG)).toBeNull();
  });

  it('replaces the QR with a notice one byte past the limit and keeps copy/download', () => {
    const { container } = render(<QrPanel value={'a'.repeat(2954)} downloadName="peer.conf" />);
    expect(container.querySelector('.qr-code')).toBeNull();
    expect(screen.getByText(TOO_LONG)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Copy' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Download' })).toBeTruthy();
  });

  it('counts UTF-8 bytes, not UTF-16 code units', () => {
    const { container } = render(<QrPanel value={'é'.repeat(1477)} />);
    expect(container.querySelector('.qr-code')).toBeNull();
    expect(screen.getByText(TOO_LONG)).toBeTruthy();
  });
});
