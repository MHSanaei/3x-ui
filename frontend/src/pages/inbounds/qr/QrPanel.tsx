import { useRef } from 'react';
import { useTranslation } from 'react-i18next';
import { Alert, Button, QRCode, Spin, Tag, Tooltip, message } from 'antd';
import { CopyOutlined, DownloadOutlined, PictureOutlined } from '@ant-design/icons';

import { ClipboardManager, FileManager } from '@/utils';
import { activateOnKey } from '@/utils/a11y';
import { fitsInQrCode } from './capacity';
import './QrPanel.css';

interface QrPanelProps {
  value: string;
  remark?: string;
  downloadName?: string;
  size?: number;
  showQr?: boolean;
  // Keeps the panel's place but hands nothing out while its text is read again: a camera would
  // still read an outdated code, so none is drawn.
  disabled?: boolean;
}

async function svgToPngBlob(svgEl: SVGSVGElement | null, size: number): Promise<Blob | null> {
  if (!svgEl) return null;
  const svgData = new XMLSerializer().serializeToString(svgEl);
  const svgBlob = new Blob([svgData], { type: 'image/svg+xml;charset=utf-8' });
  const url = URL.createObjectURL(svgBlob);
  return new Promise<Blob | null>((resolve) => {
    const img = new Image();
    img.onload = () => {
      const canvas = document.createElement('canvas');
      canvas.width = size;
      canvas.height = size;
      const ctx = canvas.getContext('2d');
      if (!ctx) {
        URL.revokeObjectURL(url);
        resolve(null);
        return;
      }
      ctx.fillStyle = '#ffffff';
      ctx.fillRect(0, 0, size, size);
      ctx.drawImage(img, 0, 0, size, size);
      URL.revokeObjectURL(url);
      canvas.toBlob((blob) => resolve(blob), 'image/png');
    };
    img.onerror = () => {
      URL.revokeObjectURL(url);
      resolve(null);
    };
    img.src = url;
  });
}

function downloadImageBlob(blob: Blob, remark: string) {
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = `${remark || 'qrcode'}.png`;
  link.click();
  URL.revokeObjectURL(url);
}

export default function QrPanel({
  value,
  remark = '',
  downloadName = '',
  size = 360,
  showQr = true,
  disabled = false,
}: QrPanelProps) {
  const { t } = useTranslation();
  const [messageApi, messageContextHolder] = message.useMessage();
  const qrRef = useRef<HTMLDivElement | null>(null);
  const qrFits = fitsInQrCode(value);

  async function copy() {
    const ok = await ClipboardManager.copyText(value);
    if (ok) messageApi.success(t('copied'));
  }

  function download() {
    if (!downloadName) return;
    FileManager.downloadTextFile(value, downloadName);
  }

  async function copyImage() {
    const svgEl = qrRef.current?.querySelector('svg') as SVGSVGElement | null;
    const blob = await svgToPngBlob(svgEl, size);
    if (!blob) return;
    try {
      await navigator.clipboard.write([new ClipboardItem({ 'image/png': blob })]);
      messageApi.success(t('copied'));
    } catch {
      downloadImageBlob(blob, remark);
    }
  }

  async function downloadImage() {
    const svgEl = qrRef.current?.querySelector('svg') as SVGSVGElement | null;
    const blob = await svgToPngBlob(svgEl, size);
    if (blob) downloadImageBlob(blob, remark);
  }

  return (
    <div className="qr-panel" inert={disabled}>
      {messageContextHolder}
      <div className="qr-panel-header">
        <Tag color="green" className="qr-remark">
          {remark}
        </Tag>
        <Tooltip title={t('copy')}>
          <Button
            size="small"
            icon={<CopyOutlined aria-hidden />}
            aria-label={t('copy')}
            onClick={copy}
          />
        </Tooltip>
        {showQr && qrFits && (
          <Tooltip title={t('downloadImage')}>
            <Button
              size="small"
              icon={<PictureOutlined aria-hidden />}
              aria-label={t('downloadImage')}
              onClick={downloadImage}
            />
          </Tooltip>
        )}
        {downloadName && (
          <Tooltip title={t('download')}>
            <Button
              size="small"
              icon={<DownloadOutlined aria-hidden />}
              aria-label={t('download')}
              onClick={download}
            />
          </Tooltip>
        )}
      </div>
      {showQr && !qrFits && <Alert type="info" showIcon title={t('qrTooLong')} />}
      {showQr && qrFits && (
        <div
          ref={qrRef}
          className="qr-panel-canvas"
          role="button"
          tabIndex={0}
          aria-label={t('copy')}
          onClick={copyImage}
          onKeyDown={(event) => activateOnKey(copyImage)(event)}
        >
          {disabled ? (
            <div className="qr-code qr-code-pending" style={{ width: size, height: size }}>
              <Spin />
            </div>
          ) : (
            <Tooltip title={t('copy')}>
              <QRCode
                className="qr-code"
                value={value}
                size={size}
                errorLevel="L"
                marginSize={2}
                type="svg"
                bordered={false}
                color="#000000"
                bgColor="#ffffff"
              />
            </Tooltip>
          )}
        </div>
      )}
    </div>
  );
}
