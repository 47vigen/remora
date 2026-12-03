import { Link, Skeleton } from "@heroui/react";
import { keepPreviousData, useQuery } from "@tanstack/react-query";

import { getStatsOptions } from "../../../../client/@tanstack/react-query.gen";
import { SectionLabel } from "../../../../components/page-header/PageHeader";
import { errorMessage } from "../../../../lib/api";
import { formatCompactNumber } from "../../../../lib/numbers";
import { useNow } from "../../../../lib/use-now";
import { SpecSheet } from "../../providers/-components/SpecSheet";

const STATS_REFRESH_MS = 60_000;
const HOUR_MS = 3_600_000;

/** Last-hour volume and first-attempt fallback rate for one alias, with a way into its logs. */
export function AliasTraffic({ name }: { name: string }) {
  const now = useNow(STATS_REFRESH_MS);
  const stats = useQuery({
    ...getStatsOptions({
      query: { alias: name, from: new Date(+now - HOUR_MS).toISOString() },
    }),
    placeholderData: keepPreviousData,
  });
  const s = stats.data?.summary;
  return (
    <section className="flex flex-col gap-3">
      <SectionLabel
        aside={
          <Link href={`/logs?alias=${encodeURIComponent(name)}`} className="text-xs">
            View logs
          </Link>
        }
      >
        Last hour
      </SectionLabel>
      {stats.isError ? (
        <p className="text-danger text-sm" role="alert">
          {errorMessage(stats.error)}
        </p>
      ) : s ? (
        s.requests === 0 ? (
          <p className="text-muted text-sm">No requests in the last hour.</p>
        ) : (
          <SpecSheet>
            <SpecSheet.Item label="Requests" mono>
              {formatCompactNumber(s.requests, 1)}
            </SpecSheet.Item>
            <SpecSheet.Item label="Fell back" mono hint="First member failed">
              {`${((s.errors / s.requests) * 100).toFixed(1)}%`}
            </SpecSheet.Item>
          </SpecSheet>
        )
      ) : (
        <Skeleton className="h-20 w-full" />
      )}
    </section>
  );
}
