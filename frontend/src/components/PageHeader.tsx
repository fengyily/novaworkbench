import type { ReactNode } from 'react';

export interface PageHeaderProps {
  /** Breadcrumb trail, rendered above the title on detail pages. */
  breadcrumb?: ReactNode;
  /** Mono eyebrow: an id, a kind, a section — structure, not decoration. */
  eyebrow?: ReactNode;
  title: ReactNode;
  description?: ReactNode;
  /** Meta row (branch, environment, updated-at…) — mono, muted. */
  meta?: ReactNode;
  /** Right-aligned action group. */
  actions?: ReactNode;
  className?: string;
}

/**
 * The single page header. Every page used to invent its own header markup
 * (six variants); they all render through this component so the top of a
 * page is the same shape everywhere.
 */
export default function PageHeader({
  breadcrumb,
  eyebrow,
  title,
  description,
  meta,
  actions,
  className,
}: PageHeaderProps) {
  return (
    <header className={className ? `page-head ${className}` : 'page-head'}>
      <div className="page-head-main">
        {breadcrumb}
        {eyebrow && <span className="page-eyebrow">{eyebrow}</span>}
        <h1 className="page-title">{title}</h1>
        {description && <p className="page-desc">{description}</p>}
        {meta && <div className="page-meta">{meta}</div>}
      </div>
      {actions && <div className="page-actions">{actions}</div>}
    </header>
  );
}
