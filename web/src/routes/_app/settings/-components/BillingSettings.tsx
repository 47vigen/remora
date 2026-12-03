import { Plus, TrashBin } from "@gravity-ui/icons";
import {
  Alert,
  Button,
  Chip,
  Form,
  Input,
  ListBox,
  NumberField,
  Select,
  Skeleton,
  Table,
  TextField,
  toast,
} from "@heroui/react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";

import type { BillingItem, BillingMode, PriceOverride } from "../../../../client";
import {
  getBillingOptions,
  getPriceOverridesOptions,
  listProvidersOptions,
  setBillingMutation,
  setPriceOverridesMutation,
} from "../../../../client/@tanstack/react-query.gen";
import { errorMessage } from "../../../../lib/api";
import { formatCost } from "../../../../lib/chart";
import { invalidateOps } from "../../../../lib/query";

const BILLING_MODES: readonly Exclude<BillingMode, "surplus">[] = ["metered", "subscription", "free"];

type BillingEdit = { mode: BillingMode; monthly_fee_usd: number | null };

function ErrorAlert({ title, error }: { title: string; error: unknown }) {
  return (
    <Alert status="danger" role="alert">
      <Alert.Indicator />
      <Alert.Content>
        <Alert.Title>{title}</Alert.Title>
        <Alert.Description>{errorMessage(error)}</Alert.Description>
      </Alert.Content>
    </Alert>
  );
}

/** Provider billing modes, monthly subscription fees, model price overrides, and 12-month per-request history. */
export function BillingSettings() {
  const queryClient = useQueryClient();
  const billing = useQuery(getBillingOptions());
  const overrides = useQuery(getPriceOverridesOptions());
  const providers = useQuery(listProvidersOptions());
  const surplusProviders = new Set(
    (providers.data?.items ?? []).filter((p) => p.kind === "surplus").map((p) => p.name),
  );

  const [edits, setEdits] = useState<Record<string, BillingEdit>>({});
  const [overrideDraft, setOverrideDraft] = useState<PriceOverride[] | null>(null);

  const saveBilling = useMutation({
    ...setBillingMutation(),
    onSuccess: async () => {
      setEdits({});
      toast.success("Billing settings saved");
      await invalidateOps(queryClient, "getBilling", "listAudit", "getStats");
    },
    onError: (e) => toast.danger(errorMessage(e)),
  });

  const saveOverrides = useMutation({
    ...setPriceOverridesMutation(),
    onSuccess: async () => {
      setOverrideDraft(null);
      toast.success("Price overrides saved");
      await invalidateOps(queryClient, "getPriceOverrides", "listAudit");
    },
    onError: (e) => toast.danger(errorMessage(e)),
  });

  const items: BillingItem[] = (billing.data?.items ?? []).map((item) => {
    const patch = edits[item.provider];
    return patch ? { ...item, ...patch } : item;
  });
  const billingDirty = Object.keys(edits).length > 0;

  const setMode = (item: BillingItem, mode: BillingMode) => {
    const currentFee = edits[item.provider]?.monthly_fee_usd ?? item.monthly_fee_usd;
    const nextFee = mode === "subscription" ? currentFee : null;
    setEdits((prev) => ({ ...prev, [item.provider]: { mode, monthly_fee_usd: nextFee } }));
  };

  const setFee = (item: BillingItem, fee: number | null) => {
    const currentMode = edits[item.provider]?.mode ?? item.mode;
    setEdits((prev) => ({ ...prev, [item.provider]: { mode: currentMode, monthly_fee_usd: fee } }));
  };

  const storedOverrides = overrides.data?.items ?? [];
  const overrideRows = overrideDraft ?? storedOverrides;
  const overridesDirty = overrideDraft !== null;

  const updateOverride = (index: number, patch: Partial<PriceOverride>) => {
    setOverrideDraft((prev) => {
      const base = prev ?? storedOverrides.map((o) => ({ ...o }));
      return base.map((row, i) => (i === index ? { ...row, ...patch } : row));
    });
  };

  const addOverride = () => {
    setOverrideDraft((prev) => [
      ...(prev ?? storedOverrides.map((o) => ({ ...o }))),
      { provider: "", model: "", price_as: "" },
    ]);
  };

  const removeOverride = (index: number) => {
    setOverrideDraft((prev) => {
      const base = prev ?? storedOverrides.map((o) => ({ ...o }));
      return base.filter((_, i) => i !== index);
    });
  };

  const history = billing.data?.history ?? [];

  return (
    <div className="flex flex-col gap-8">
      <div className="flex flex-col gap-3">
        <div className="flex items-center justify-between gap-3">
          <h3 className="text-sm font-medium">Providers</h3>
        </div>
        {billing.isError ? (
          <ErrorAlert title="Could not load billing settings" error={billing.error} />
        ) : billing.isPending ? (
          <Skeleton className="h-32 w-full" />
        ) : (
          <Form
            className="flex flex-col gap-3"
            onSubmit={(e) => {
              e.preventDefault();
              saveBilling.mutate({
                body: {
                  items: items.map((r) => ({
                    provider: r.provider,
                    mode: r.mode,
                    ...(r.mode === "subscription" && r.monthly_fee_usd !== null
                      ? { monthly_fee_usd: r.monthly_fee_usd }
                      : {}),
                  })),
                },
              });
            }}
          >
            {items.length === 0 ? (
              <p className="text-muted text-sm">No providers configured yet.</p>
            ) : (
              <Table>
                <Table.ScrollContainer>
                  <Table.Content aria-label="Provider billing">
                    <Table.Header>
                      <Table.Column isRowHeader>Provider</Table.Column>
                      <Table.Column>Mode</Table.Column>
                      <Table.Column>Monthly fee (USD)</Table.Column>
                    </Table.Header>
                    <Table.Body items={items} dependencies={[edits, providers.data]}>
                      {(item) => {
                        const rowModes: readonly BillingMode[] =
                          surplusProviders.has(item.provider) || item.mode === "surplus"
                            ? ["surplus", ...BILLING_MODES]
                            : BILLING_MODES;
                        return (
                          <Table.Row id={item.provider}>
                            <Table.Cell>
                              <span className="flex items-center gap-2">
                                <span className="font-mono text-[13px]">{item.provider}</span>
                                {item.default && !edits[item.provider] ? (
                                  <Chip size="sm" variant="soft">
                                    <Chip.Label className="text-[11px]">default</Chip.Label>
                                  </Chip>
                                ) : null}
                              </span>
                            </Table.Cell>
                            <Table.Cell>
                              <Select
                                aria-label={`Billing mode for ${item.provider}`}
                                className="w-40"
                                value={item.mode}
                                onChange={(v) => {
                                  const next = rowModes.find((m) => m === v);
                                  if (next) setMode(item, next);
                                }}
                              >
                                <Select.Trigger>
                                  <Select.Value />
                                  <Select.Indicator />
                                </Select.Trigger>
                                <Select.Popover>
                                  <ListBox aria-label={`Billing mode for ${item.provider}`}>
                                    {rowModes.map((m) => (
                                      <ListBox.Item key={m} id={m} textValue={m}>
                                        {m}
                                        <ListBox.ItemIndicator />
                                      </ListBox.Item>
                                    ))}
                                  </ListBox>
                                </Select.Popover>
                              </Select>
                            </Table.Cell>
                            <Table.Cell>
                              <NumberField
                                aria-label={`Monthly fee for ${item.provider}`}
                                className="w-36"
                                value={item.mode === "subscription" ? (item.monthly_fee_usd ?? Number.NaN) : Number.NaN}
                                isDisabled={item.mode !== "subscription"}
                                minValue={0}
                                step={0.01}
                                formatOptions={{ minimumFractionDigits: 0, maximumFractionDigits: 2 }}
                                onChange={(v) => setFee(item, Number.isNaN(v) ? null : v)}
                              >
                                <NumberField.Group>
                                  <NumberField.Input
                                    className="font-mono"
                                    placeholder={item.mode === "subscription" ? "0.00" : "—"}
                                  />
                                </NumberField.Group>
                              </NumberField>
                            </Table.Cell>
                          </Table.Row>
                        );
                      }}
                    </Table.Body>
                  </Table.Content>
                </Table.ScrollContainer>
              </Table>
            )}
            {saveBilling.error ? (
              <ErrorAlert title="Could not save billing settings" error={saveBilling.error} />
            ) : null}
            {items.length > 0 ? (
              <div className="flex justify-end">
                <Button
                  type="submit"
                  size="sm"
                  variant="primary"
                  isDisabled={!billingDirty}
                  isPending={saveBilling.isPending}
                >
                  Save billing
                </Button>
              </div>
            ) : null}
          </Form>
        )}
      </div>

      <div className="border-separator flex flex-col gap-3 border-t pt-6">
        <div className="flex items-center justify-between gap-3">
          <div className="flex flex-col gap-0.5">
            <h3 className="text-sm font-medium">Price overrides</h3>
            <p className="text-muted text-xs">
              Map a provider model to a catalogue entry (&lt;source&gt;/&lt;model&gt;).
            </p>
          </div>
          <Button size="sm" variant="secondary" onPress={addOverride}>
            <Plus aria-hidden="true" />
            Add override
          </Button>
        </div>
        {overrides.isError ? (
          <ErrorAlert title="Could not load price overrides" error={overrides.error} />
        ) : overrides.isPending ? (
          <Skeleton className="h-20 w-full" />
        ) : (
          <Form
            className="flex flex-col gap-3"
            onSubmit={(e) => {
              e.preventDefault();
              saveOverrides.mutate({
                body: {
                  items: overrideRows.map((r) => ({
                    provider: r.provider.trim(),
                    model: r.model.trim(),
                    price_as: r.price_as.trim(),
                  })),
                },
              });
            }}
          >
            {overrideRows.length === 0 ? (
              <p className="text-muted text-sm">No price overrides configured.</p>
            ) : (
              <div className="flex flex-col gap-2">
                {overrideRows.map((row, index) => (
                  <div key={index} className="grid grid-cols-1 items-center gap-2 sm:grid-cols-[1fr_1fr_1.5fr_auto]">
                    <TextField
                      aria-label={`Override provider ${index + 1}`}
                      value={row.provider}
                      onChange={(provider) => updateOverride(index, { provider })}
                    >
                      <Input className="font-mono text-[13px]" placeholder="provider" />
                    </TextField>
                    <TextField
                      aria-label={`Override model ${index + 1}`}
                      value={row.model}
                      onChange={(model) => updateOverride(index, { model })}
                    >
                      <Input className="font-mono text-[13px]" placeholder="model" />
                    </TextField>
                    <TextField
                      aria-label={`Price as ${index + 1}`}
                      value={row.price_as}
                      onChange={(price_as) => updateOverride(index, { price_as })}
                    >
                      <Input className="font-mono text-[13px]" placeholder="source/model" />
                    </TextField>
                    <Button
                      isIconOnly
                      size="sm"
                      variant="ghost"
                      className="text-muted hover:text-danger justify-self-end"
                      aria-label={`Remove override ${index + 1}`}
                      onPress={() => removeOverride(index)}
                    >
                      <TrashBin aria-hidden="true" />
                    </Button>
                  </div>
                ))}
              </div>
            )}
            {saveOverrides.error ? (
              <ErrorAlert title="Could not save price overrides" error={saveOverrides.error} />
            ) : null}
            {overrideRows.length > 0 || overridesDirty ? (
              <div className="flex justify-end">
                <Button
                  type="submit"
                  size="sm"
                  variant="primary"
                  isDisabled={!overridesDirty}
                  isPending={saveOverrides.isPending}
                >
                  Save overrides
                </Button>
              </div>
            ) : null}
          </Form>
        )}
      </div>

      <div className="border-separator flex flex-col gap-3 border-t pt-6">
        <div className="flex flex-col gap-0.5">
          <h3 className="text-sm font-medium">Monthly history</h3>
          <p className="text-muted text-xs">Per-request cost; subscription fees not included</p>
        </div>
        {billing.isError ? null : billing.isPending ? (
          <Skeleton className="h-24 w-full" />
        ) : history.length === 0 ? (
          <p className="text-muted text-sm">No monthly cost history yet.</p>
        ) : (
          <Table>
            <Table.ScrollContainer>
              <Table.Content aria-label="Monthly billing history">
                <Table.Header>
                  <Table.Column isRowHeader>Month</Table.Column>
                  <Table.Column>Provider</Table.Column>
                  <Table.Column className="text-end">Actual</Table.Column>
                  <Table.Column className="text-end">List price</Table.Column>
                  <Table.Column className="text-end">Saved</Table.Column>
                  <Table.Column className="text-end">Unpriced</Table.Column>
                </Table.Header>
                <Table.Body items={history.map((h) => ({ ...h, id: `${h.month}:${h.provider}` }))}>
                  {(h) => {
                    const unpriced = Math.max(h.unpriced.actual, h.unpriced.equivalent);
                    return (
                      <Table.Row id={h.id}>
                        <Table.Cell className="font-mono text-[13px] whitespace-nowrap">{h.month}</Table.Cell>
                        <Table.Cell className="font-mono text-[13px]">{h.provider}</Table.Cell>
                        <Table.Cell className="text-end font-mono text-[13px] tabular-nums">
                          {formatCost(h.actual_cost_usd)}
                        </Table.Cell>
                        <Table.Cell className="text-end font-mono text-[13px] tabular-nums">
                          {formatCost(h.equivalent_cost_usd)}
                        </Table.Cell>
                        <Table.Cell className="text-end font-mono text-[13px] tabular-nums">
                          {formatCost(h.saving_usd)}
                        </Table.Cell>
                        <Table.Cell className="text-muted text-end font-mono text-[13px] tabular-nums">
                          {unpriced > 0 ? unpriced : "–"}
                        </Table.Cell>
                      </Table.Row>
                    );
                  }}
                </Table.Body>
              </Table.Content>
            </Table.ScrollContainer>
          </Table>
        )}
      </div>
    </div>
  );
}
