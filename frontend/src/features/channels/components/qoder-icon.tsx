import React from 'react';

interface QoderIconProps {
  size?: number | string;
  className?: string;
  style?: React.CSSProperties;
}

/**
 * Qoder channel badge. Qoder ships no public logo in @lobehub/icons, so this is a
 * neutral monogram that keeps the channel list visually consistent.
 */
export const QoderIcon: React.FC<QoderIconProps> = ({ size = 20, className = '', style = {}, ...rest }) => {
  return (
    <svg
      height={size}
      width={size}
      style={{ flex: '0 0 auto', lineHeight: 1, ...style }}
      viewBox="0 0 24 24"
      xmlns="http://www.w3.org/2000/svg"
      className={className}
      {...rest}
    >
      <title>Qoder</title>
      <rect x="1" y="1" width="22" height="22" rx="6" fill="#111827" />
      <path
        d="M12 6.2a5.8 5.8 0 1 0 3.55 10.39l1.6 1.6a.9.9 0 0 0 1.27-1.27l-1.6-1.6A5.8 5.8 0 0 0 12 6.2Zm0 1.8a4 4 0 1 1 0 8 4 4 0 0 1 0-8Z"
        fill="#ffffff"
      />
    </svg>
  );
};
