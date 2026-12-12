import type { MouseEvent } from 'react';

const OWN_CLICK_TARGET = [
  'a',
  'button',
  'input',
  'label',
  'select',
  'textarea',
  '[role="button"]',
  '[role="switch"]',
  '[role="checkbox"]',
  '.ant-table-selection-column',
  '.client-traffic-cell',
  '[data-row-click-ignore]',
].join(',');

// Controls inside a client row or card keep their own click; only a click on the
// row body opens the client info, the same as the info button.
export function isRowInfoClick(event: MouseEvent<HTMLElement>): boolean {
  const row = event.currentTarget;
  const target = event.target;
  if (!(target instanceof Element) || !row.contains(target)) return false;
  const control = target.closest(OWN_CLICK_TARGET);
  if (control && row.contains(control)) return false;
  const selection = window.getSelection();
  if (!selection?.toString()) return true;
  for (let i = 0; i < selection.rangeCount; i++) {
    if (selection.getRangeAt(i).intersectsNode(row)) return false;
  }
  return true;
}
