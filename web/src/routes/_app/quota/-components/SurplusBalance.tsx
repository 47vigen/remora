import { Link } from "@heroui/react";

import type { QuotaBalance } from "../../../../client/types.gen";
import { formatRelative } from "../../../../lib/time";
import { ProviderMark } from "../../providers/-components/ProviderMark";

/** Credit balances for Surplus providers, shown above subscription account quotas. */
export function SurplusBalance({ balances, now }: { balances: readonly QuotaBalance[]; now: Date }) {
  return (
    <section aria-label="Balances" className="border-border bg-surface overflow-hidden rounded-sm border">
      <header className="border-border flex items-center justify-between border-b px-4 py-3">
        <h2 className="label-caps text-muted">Balances</h2>
      </header>
      <ul className="divide-separator flex flex-col divide-y">
        {balances.map((b) => (
          <li key={b.provider} className="flex flex-wrap items-center justify-between gap-3 px-4 py-3">
            <div className="flex min-w-0 items-center gap-2.5">
              <ProviderMark type={b.provider} name={b.provider} />
              <div className="flex min-w-0 flex-col gap-0.5">
                <Link
                  href={`/providers/${b.provider}`}
                  className="text-foreground truncate font-mono text-sm font-medium no-underline"
                >
                  {b.provider}
                </Link>
                {b.error ? (
                  <span className="text-danger truncate text-xs" title={b.error}>
                    {b.error}
                  </span>
                ) : null}
              </div>
            </div>
            <div className="flex items-center gap-4">
              <span className="text-foreground font-mono text-sm font-medium tabular-nums">
                {`$${b.credit_usd.toFixed(2)}`}
              </span>
              <span className="text-muted text-xs whitespace-nowrap">{formatRelative(b.checked_at, now)}</span>
            </div>
          </li>
        ))}
      </ul>
    </section>
  );
}
