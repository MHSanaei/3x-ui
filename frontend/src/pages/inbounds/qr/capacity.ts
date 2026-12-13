// QrPanel encodes at error level L; QR version 40 holds 2953 UTF-8 bytes at that
// level, and @rc-component/qrcode throws "Data too long" past it.
const QR_MAX_BYTES = 2953;
const UTF8_ENCODER = new TextEncoder();

export function fitsInQrCode(value: string): boolean {
  return UTF8_ENCODER.encode(value).byteLength <= QR_MAX_BYTES;
}
