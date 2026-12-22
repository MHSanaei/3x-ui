import { cloneElement, isValidElement, type ReactElement, type ReactNode } from 'react';
import { Tooltip } from 'antd';

// Icon and text on desktop. On mobile the icon alone, with the text in a tooltip; page-shell.css
// spreads a strip of `cat-tab-icon` tabs over the full width.
export function catTabLabel(icon: ReactNode, text: ReactNode, iconsOnly: boolean): ReactNode {
  if (iconsOnly) {
    // Callers hide the icon for the desktop label; here it is the tab's only name.
    const labelledIcon =
      typeof text === 'string' && isValidElement(icon)
        ? cloneElement(icon as ReactElement<{ 'aria-label'?: string; 'aria-hidden'?: boolean }>, {
            'aria-label': text,
            'aria-hidden': undefined,
          })
        : icon;
    return (
      <Tooltip title={text}>
        <span className="cat-tab-icon">{labelledIcon}</span>
      </Tooltip>
    );
  }
  return (
    <span style={{ display: 'inline-flex', alignItems: 'center' }}>
      {icon}
      <span>{text}</span>
    </span>
  );
}
