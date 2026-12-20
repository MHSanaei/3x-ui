import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';

import SubQrButton from '@/pages/sub/SubQrButton';

// The public subscription page has no error boundary: a QR payload past the
// version-40 capacity used to blank it. Long AmneziaWG vpn:// links get there.
const TOO_LONG = /Too long to display as a QR code/;

function open(value: string) {
  const view = render(<SubQrButton value={value} label="awg" onCopy={() => {}} />);
  fireEvent.click(screen.getByRole('button', { name: 'QR' }));
  return view;
}

describe('SubQrButton capacity', () => {
  it('draws the QR up to the 2953-byte level-L limit', () => {
    open(`vpn://${'a'.repeat(2947)}`);
    expect(document.querySelector('.sub-qr-modal-code canvas')).not.toBeNull();
    expect(screen.queryByText(TOO_LONG)).toBeNull();
  });

  it('shows the notice past the limit and keeps the copyable link', () => {
    const link = `vpn://${'a'.repeat(2948)}`;
    open(link);
    expect(document.querySelector('.sub-qr-modal-code canvas')).toBeNull();
    expect(screen.getByText(TOO_LONG)).toBeTruthy();
    expect((screen.getByRole('textbox') as HTMLTextAreaElement).value).toBe(link);
    expect(screen.getByRole('button', { name: /Copy/ })).toBeTruthy();
    expect(screen.queryByRole('button', { name: /Save QR/ })).toBeNull();
  });
});
