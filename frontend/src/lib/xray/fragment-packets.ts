/** Whether the core takes this as a fragment `packets` value; an empty one means all of them. */
export function isFragmentPackets(value: unknown): boolean {
  const text = String(value ?? '').trim();
  if (text === '' || text === 'tlshello') return true;
  // Packets count from 1, and the core takes a lone number as a range of one.
  return /^\d+(-\d+)?$/.test(text) && text.split('-').every((packet) => Number(packet) > 0);
}
