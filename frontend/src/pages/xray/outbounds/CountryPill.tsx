import type { ComponentPropsWithRef } from 'react';
import { CloudOutlined } from '@ant-design/icons';

interface CountryPillProps extends ComponentPropsWithRef<'span'> {
  flag: string;
  name: string;
  warp?: string;
}

// The rest carries the handlers and the ref that a wrapping Tooltip puts on its child.
export default function CountryPill({
  flag,
  name,
  warp,
  className = '',
  ...rest
}: CountryPillProps) {
  const isWarp = !!warp && warp.toLowerCase() !== 'off';
  return (
    <span {...rest} className={`country-pill${isWarp ? ' warp-on' : ''} ${className}`.trim()}>
      {isWarp && <CloudOutlined aria-hidden className="warp-cloud-icon" />}
      {flag && <span>{flag}</span>}
      <span>{name}</span>
    </span>
  );
}
