import { Button, Chip, cn, Table } from "@heroui/react";

import type { ProviderKey, ProviderKeyState } from "../../../../client/types.gen";
import { StatusChip } from "../../../../components/status-chip/StatusChip";
import { formatCompactNumber } from "../../../../lib/numbers";
import { formatRelative } from "../../../../lib/time";
import { useNow } from "../../../../lib/use-now";

function StateBadge({ keyItem }: { keyItem: ProviderKey }) {
  const state: ProviderKeyState = keyItem.state ?? "active";
  if (state === "off") {
    return (
      <Chip color="default" variant="soft" size="sm" data-color="default" className="gap-1.5 pl-1.5">
        <span aria-hidden="true" className="bg-muted size-1.5 shrink-0 rounded-full" />
        <Chip.Label className="text-[11px]">Off</Chip.Label>
      </Chip>
    );
  }
  return <StatusChip status={state} until={keyItem.cooling_until} />;
}

export function ProviderKeysTable({
  items,
  priorityApplies = true,
  enablingKey,
  now,
  onEnable,
}: {
  items: ProviderKey[];
  /** False when the provider's key strategy ignores priorities. */
  priorityApplies?: boolean;
  /** The key name currently being re-enabled, if any. */
  enablingKey?: string;
  now?: Date;
  onEnable(keyName: string): void;
}) {
  const tick = useNow(60_000);
  const currentTime = now ?? tick;
  return (
    <Table>
      <Table.ScrollContainer>
        <Table.Content aria-label="Provider keys">
          <Table.Header>
            <Table.Column isRowHeader>Name</Table.Column>
            <Table.Column className="text-end">Priority</Table.Column>
            <Table.Column>State</Table.Column>
            <Table.Column className="text-end">Served (24 h)</Table.Column>
            <Table.Column className="text-end">Failures (24 h)</Table.Column>
            <Table.Column>Last used</Table.Column>
          </Table.Header>
          <Table.Body>
            {items.map((k) => {
              const state: ProviderKeyState = k.state ?? "active";
              const failures = k.failures_24h ?? 0;
              return (
                <Table.Row key={k.id ?? k.name} id={k.id ?? k.name} aria-label={k.name}>
                  <Table.Cell>
                    <span className="font-mono text-[13px]">{k.name}</span>
                  </Table.Cell>
                  <Table.Cell
                    className={cn("text-end font-mono text-[13px] tabular-nums", !priorityApplies && "opacity-50")}
                  >
                    {k.priority !== null && k.priority !== undefined ? k.priority : "—"}
                  </Table.Cell>
                  <Table.Cell>
                    <div className="flex flex-col items-start gap-1">
                      <StateBadge keyItem={k} />
                      {state === "disabled" && k.disabled_reason ? (
                        <span className="text-muted max-w-xs text-xs" dir="auto">
                          {k.disabled_reason}
                        </span>
                      ) : null}
                      {state === "disabled" ? (
                        <Button
                          size="sm"
                          variant="secondary"
                          isPending={enablingKey === k.name}
                          onPress={() => onEnable(k.name)}
                        >
                          Re-enable
                        </Button>
                      ) : null}
                    </div>
                  </Table.Cell>
                  <Table.Cell className="text-end font-mono text-[13px] tabular-nums">
                    {formatCompactNumber(k.served_24h ?? 0)}
                  </Table.Cell>
                  <Table.Cell
                    className={cn("text-end font-mono text-[13px] tabular-nums", failures > 0 && "text-danger")}
                  >
                    {formatCompactNumber(failures)}
                  </Table.Cell>
                  <Table.Cell className="text-muted text-[13px] whitespace-nowrap">
                    {k.last_used_at ? (
                      <time dateTime={k.last_used_at} title={new Date(k.last_used_at).toLocaleString()}>
                        {formatRelative(k.last_used_at, currentTime)}
                      </time>
                    ) : (
                      "—"
                    )}
                  </Table.Cell>
                </Table.Row>
              );
            })}
          </Table.Body>
        </Table.Content>
      </Table.ScrollContainer>
    </Table>
  );
}
