import { ArrowLeft, TrashBin } from "@gravity-ui/icons";
import {
  Alert,
  AlertDialog,
  Button,
  Description,
  FieldError,
  Form,
  Input,
  Label,
  Link,
  ListBox,
  NumberField,
  Select,
  Spinner,
  Switch,
  Tag,
  TagGroup,
  TextField,
} from "@heroui/react";
import { keepPreviousData, useMutation, useQueries, useQuery } from "@tanstack/react-query";
import { createFileRoute, useBlocker, useNavigate } from "@tanstack/react-router";
import { useMemo, useState } from "react";

import {
  createAliasMutation,
  deleteAliasMutation,
  getAliasOptions,
  getProviderModelsOptions,
  getStatsOptions,
  listAccountsOptions,
  listAliasesOptions,
  listCoolingOptions,
  listProvidersOptions,
  updateAliasMutation,
} from "../../../client/@tanstack/react-query.gen";
import { AddCombo } from "../../../components/add-combo/AddCombo";
import { ConfirmDelete } from "../../../components/confirm-delete/ConfirmDelete";
import { PageHeader, SectionLabel } from "../../../components/page-header/PageHeader";
import { errorMessage } from "../../../lib/api";
import { formatCost } from "../../../lib/chart";
import { parseListSearch } from "../../../lib/list-search";
import { invalidateOps } from "../../../lib/query";
import { StrategyIcon, StrategyValue } from "../../../lib/routing";
import { useNow } from "../../../lib/use-now";
import { AliasTraffic } from "./-components/AliasTraffic";
import { ChainPreview } from "./-components/ChainPreview";
import { MemberList } from "./-components/MemberList";
import { useChainPreview } from "./-hooks/useChainPreview";
import {
  ALIAS_KINDS,
  ALIAS_STRATEGIES,
  type AliasDraft,
  type AliasTarget,
  aliasFromDraft,
  CAPABILITY_SUGGESTIONS,
  chainNodes,
  draftFromAlias,
  EMPTY_DRAFT,
  memberOptions,
  type ModelSource,
  validateAliasDraft,
} from "./-lib/alias-form";

const NEW = "new";
const STATS_REFRESH_MS = 60_000;
const HOUR_MS = 3_600_000;
/** The API caps a page at 200; the add box offers what fits in one page of each list. */
const MAX_LIMIT = 200;

export const Route = createFileRoute("/_app/aliases/$name")({
  component: AliasPage,
});

function AliasPage() {
  const { name } = Route.useParams();
  const isNew = name === NEW;
  const alias = useQuery({ ...getAliasOptions({ path: { name } }), enabled: !isNew });

  if (isNew) return <AliasEditor key={NEW} initial={EMPTY_DRAFT} original={undefined} />;
  if (alias.isPending)
    return (
      <div className="flex justify-center py-12">
        <Spinner />
      </div>
    );
  if (alias.isError)
    return (
      <Alert status="danger" role="alert">
        <Alert.Indicator />
        <Alert.Content>
          <Alert.Title>Could not load this alias</Alert.Title>
          <Alert.Description>{errorMessage(alias.error)}</Alert.Description>
        </Alert.Content>
      </Alert>
    );
  return <AliasEditor key={name} initial={draftFromAlias(alias.data)} original={name} />;
}

function AliasEditor({ initial, original }: { initial: AliasDraft; original: string | undefined }) {
  const navigate = useNavigate();
  const queryClient = Route.useRouteContext({ select: (c) => c.queryClient });
  const [draft, setDraft] = useState<AliasDraft>(initial);
  const [savedDraft, setSavedDraft] = useState(initial);
  const [submitted, setSubmitted] = useState(false);
  const [memberError, setMemberError] = useState<string>();
  const [confirmDelete, setConfirmDelete] = useState(false);
  const preview = useChainPreview(draft);

  const aliases = useQuery(listAliasesOptions({ query: { limit: MAX_LIMIT } }));
  const providers = useQuery(listProvidersOptions({ query: { limit: MAX_LIMIT } }));
  const surplusProviders = useMemo(
    () => (providers.data?.items ?? []).filter((p) => p.kind === "surplus"),
    [providers.data],
  );
  const surplusModels = useQueries({
    queries: surplusProviders.map((p) => getProviderModelsOptions({ path: { name: p.name } })),
  });
  const accounts = useQuery(listAccountsOptions({ query: { limit: MAX_LIMIT } }));
  const cooling = useQuery(listCoolingOptions({ query: { limit: MAX_LIMIT } }));
  const now = useNow(STATS_REFRESH_MS);
  const stats = useQuery({
    ...getStatsOptions({
      query: { group_by: "model", groups_only: true, from: new Date(+now - HOUR_MS).toISOString() },
    }),
    enabled: draft.members.some((member) => member.includes("/")),
    placeholderData: keepPreviousData,
  });
  const successRates = useMemo(
    () => new Map(stats.data?.groups.map(({ name, summary }) => [name, 1 - summary.error_rate])),
    [stats.data],
  );
  const aliasStats = useQuery({
    ...getStatsOptions({ query: { alias: original ?? "" } }),
    enabled: original !== undefined,
    placeholderData: keepPreviousData,
  });
  const aliasSummary = aliasStats.data?.summary;
  const aliasUnpriced = aliasSummary ? Math.max(aliasSummary.unpriced.actual, aliasSummary.unpriced.equivalent) : 0;

  const options = useMemo(() => {
    const surplusByName = new Map(surplusProviders.map((p, i) => [p.name, surplusModels[i]?.data?.models ?? []]));
    const sources: ModelSource[] = [
      ...(providers.data?.items ?? []).map((p) =>
        p.kind === "surplus" ? { name: p.name, models: surplusByName.get(p.name) } : { name: p.name },
      ),
      ...(accounts.data?.items ?? []).map((a) => ({ name: a.provider, models: a.models })),
    ];
    const all = memberOptions(
      (aliases.data?.items ?? []).map((a) => a.name),
      sources,
      draft.name.trim(),
    );
    const taken = new Set(draft.members);
    return [
      { title: "Aliases", items: all.aliases.filter((a) => !taken.has(a)) },
      { title: "Provider models", items: all.models.filter((m) => !taken.has(m)) },
    ];
  }, [aliases.data, providers.data, surplusProviders, surplusModels, accounts.data, draft.members, draft.name]);
  const coolingUntil = useMemo(() => {
    const until = new Map(
      (cooling.data?.items ?? [])
        .filter((c) => !c.reason.startsWith("slow at ")) // only some aliases: the preview knows
        .map((c) => [`${c.provider}/${c.model}`, c.until]),
    );
    for (const t of preview.chain ?? []) if (t.coolingUntil) until.set(`${t.provider}/${t.model}`, t.coolingUntil);
    return until;
  }, [cooling.data, preview.chain]);
  const coolingRefs = useMemo(() => new Set(coolingUntil.keys()), [coolingUntil]);
  const marketByRef = useMemo(() => {
    const map = new Map<string, NonNullable<AliasTarget["market"]>>();
    for (const t of preview.chain ?? []) if (t.market) map.set(`${t.provider}/${t.model}`, t.market);
    return map;
  }, [preview.chain]);
  const nodes = useMemo(
    () =>
      chainNodes(
        draft.members,
        new Map((aliases.data?.items ?? []).map((a) => [a.name, a.members])),
        coolingUntil,
        draft.name.trim(),
        marketByRef,
      ),
    [draft.members, draft.name, aliases.data, coolingUntil, marketByRef],
  );
  const isDirty = JSON.stringify(draft) !== JSON.stringify(savedDraft);
  const canSave = original === undefined || isDirty;
  const blocker = useBlocker({
    shouldBlockFn: ({ current, next }) => current.pathname !== next.pathname,
    disabled: !isDirty,
    withResolver: true,
  });

  const errors = validateAliasDraft(draft);
  const shown = submitted ? errors : {};
  const set = (patch: Partial<AliasDraft>) => setDraft((d) => ({ ...d, ...patch }));

  const refreshAliases = () => invalidateOps(queryClient, "listAliases", "getAlias", "getAliasChain", "listCooling");
  const create = useMutation({
    ...createAliasMutation(),
    onSuccess: async ({ name }) => {
      await refreshAliases();
      await navigate({ to: "/aliases/$name", params: { name }, ignoreBlocker: true });
    },
  });
  const update = useMutation({
    ...updateAliasMutation(),
    onSuccess: (a, { body }) => {
      const saved = draftFromAlias(a);
      setSavedDraft(saved);
      setDraft((current) => (JSON.stringify(aliasFromDraft(current)) === JSON.stringify(body) ? saved : current));
      return refreshAliases();
    },
  });
  const remove = useMutation({
    ...deleteAliasMutation(),
    onSuccess: async () => {
      setConfirmDelete(false);
      await refreshAliases();
      await navigate({ to: "/aliases", search: parseListSearch({}), ignoreBlocker: true });
    },
  });
  const saveError = create.error ?? update.error;
  const isSaving = create.isPending || update.isPending;

  const save = () => {
    if (!canSave || isSaving) return;
    setSubmitted(true);
    if (Object.keys(errors).length > 0) return;
    const body = aliasFromDraft(draft);
    if (original === undefined) create.mutate({ body });
    else update.mutate({ path: { name: original }, body });
  };

  const addMember = (ref: string) => {
    if (draft.members.includes(ref)) {
      setMemberError(`“${ref}” is listed twice.`);
      return false;
    }
    if (ref === draft.name.trim()) {
      setMemberError("An alias cannot contain itself.");
      return false;
    }
    setMemberError(undefined);
    set({ members: [...draft.members, ref] });
    return true;
  };

  const legend = "label-caps text-muted pt-4 pb-3";

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        before={
          <Link href="/aliases" className="text-muted hover:text-foreground w-fit gap-1.5 text-sm no-underline">
            <ArrowLeft aria-hidden="true" className="size-4" />
            Aliases
          </Link>
        }
        title={<span className="font-mono">{original ?? "New alias"}</span>}
        description={
          original === undefined
            ? "Name it, choose its kind, and list the members to try in order."
            : "The strategy picks the first member; requests fall back past any that fail or are cooling."
        }
        actions={
          <>
            {isDirty ? (
              <output className="label-caps text-warning flex items-center gap-1.5">
                <span aria-hidden="true" className="bg-warning size-1.5 rounded-full" />
                Unsaved changes
              </output>
            ) : null}
            {original !== undefined ? (
              <Button size="sm" variant="danger-soft" onPress={() => setConfirmDelete(true)}>
                <TrashBin aria-hidden="true" className="size-4" />
                Delete
              </Button>
            ) : null}
            <Button size="sm" variant="primary" isDisabled={!canSave} isPending={isSaving} onPress={save}>
              {original === undefined ? "Create alias" : "Save"}
            </Button>
          </>
        }
      />
      {saveError ? (
        <Alert status="danger" role="alert">
          <Alert.Indicator />
          <Alert.Content>
            <Alert.Title>Could not save this alias</Alert.Title>
            <Alert.Description>{errorMessage(saveError)}</Alert.Description>
          </Alert.Content>
        </Alert>
      ) : null}
      <div className="grid grid-cols-1 items-start gap-6 lg:grid-cols-[minmax(0,1fr)_minmax(0,26rem)]">
        <Form
          className="bg-surface border-border divide-separator flex flex-col divide-y rounded-sm border"
          onSubmit={(e) => {
            e.preventDefault();
            save();
          }}
        >
          <fieldset className="min-w-0 px-4 pb-4">
            <legend className={legend}>Identity</legend>
            <div className="grid gap-4 sm:grid-cols-2">
              <TextField
                value={draft.name}
                onChange={(name) => set({ name })}
                isReadOnly={original !== undefined}
                isRequired
                isInvalid={shown.name !== undefined}
              >
                <Label>Name</Label>
                <Input className="font-mono" placeholder="fast" />
                {original !== undefined ? (
                  <Description>An alias keeps its name; create a new one to rename.</Description>
                ) : null}
                <FieldError>{shown.name}</FieldError>
              </TextField>
              <Select
                value={draft.kind}
                onChange={(k) => set({ kind: ALIAS_KINDS.find((x) => x === k) ?? draft.kind })}
              >
                <Label>Kind</Label>
                <Select.Trigger>
                  <Select.Value />
                  <Select.Indicator />
                </Select.Trigger>
                <Select.Popover>
                  <ListBox aria-label="Kind">
                    {ALIAS_KINDS.map((k) => (
                      <ListBox.Item key={k} id={k} textValue={k}>
                        {k}
                        <ListBox.ItemIndicator />
                      </ListBox.Item>
                    ))}
                  </ListBox>
                </Select.Popover>
              </Select>
              <Select
                value={draft.strategy}
                onChange={(v) => {
                  const strategy = ALIAS_STRATEGIES.find((x) => x.id === v)?.id ?? draft.strategy;
                  set({ strategy, ...(strategy !== "cost" ? { costMix: null } : {}) });
                }}
              >
                <Label>Strategy</Label>
                <Select.Trigger>
                  <Select.Value>
                    {({ selectedText }) => <StrategyValue id={draft.strategy} text={selectedText ?? ""} />}
                  </Select.Value>
                  <Select.Indicator />
                </Select.Trigger>
                <Description>{ALIAS_STRATEGIES.find((x) => x.id === draft.strategy)?.description}</Description>
                <Select.Popover placement="bottom start">
                  <ListBox aria-label="Strategy">
                    {ALIAS_STRATEGIES.map((s) => (
                      <ListBox.Item key={s.id} id={s.id} textValue={s.label}>
                        <StrategyIcon id={s.id} />
                        <div className="flex min-w-0 flex-1 flex-col">
                          <Label>{s.label}</Label>
                          <Description>{s.description}</Description>
                        </div>
                        <ListBox.ItemIndicator />
                      </ListBox.Item>
                    ))}
                  </ListBox>
                </Select.Popover>
              </Select>
            </div>
          </fieldset>
          {draft.strategy === "cost" ? (
            <fieldset className="min-w-0 px-4 pb-4">
              <legend className={legend}>Token mix</legend>
              <div className="flex flex-col gap-4">
                <Switch
                  isSelected={draft.costMix !== null}
                  onChange={(pinned) => set({ costMix: pinned ? { in: 0.75, out: 0.25, cache: 0 } : null })}
                >
                  <Switch.Content>
                    <Switch.Control>
                      <Switch.Thumb />
                    </Switch.Control>
                    <Label>Pin the mix</Label>
                  </Switch.Content>
                  <Description>Off: learned from the last 7 days of requests (3:1 until 50 requests).</Description>
                </Switch>
                {draft.costMix !== null ? (
                  <div className="grid gap-4 sm:grid-cols-3">
                    <NumberField
                      value={draft.costMix.in}
                      onChange={(v) =>
                        set({
                          costMix: {
                            ...(draft.costMix ?? { in: 0, out: 0, cache: 0 }),
                            in: Number.isNaN(v) ? 0 : v,
                          },
                        })
                      }
                      minValue={0}
                      step={0.05}
                      formatOptions={{ minimumFractionDigits: 0, maximumFractionDigits: 4 }}
                      isInvalid={shown.costMix !== undefined}
                    >
                      <Label>Input</Label>
                      <NumberField.Group>
                        <NumberField.Input className="font-mono" />
                      </NumberField.Group>
                    </NumberField>
                    <NumberField
                      value={draft.costMix.out}
                      onChange={(v) =>
                        set({
                          costMix: {
                            ...(draft.costMix ?? { in: 0, out: 0, cache: 0 }),
                            out: Number.isNaN(v) ? 0 : v,
                          },
                        })
                      }
                      minValue={0}
                      step={0.05}
                      formatOptions={{ minimumFractionDigits: 0, maximumFractionDigits: 4 }}
                      isInvalid={shown.costMix !== undefined}
                    >
                      <Label>Output</Label>
                      <NumberField.Group>
                        <NumberField.Input className="font-mono" />
                      </NumberField.Group>
                    </NumberField>
                    <NumberField
                      value={draft.costMix.cache}
                      onChange={(v) =>
                        set({
                          costMix: {
                            ...(draft.costMix ?? { in: 0, out: 0, cache: 0 }),
                            cache: Number.isNaN(v) ? 0 : v,
                          },
                        })
                      }
                      minValue={0}
                      step={0.05}
                      formatOptions={{ minimumFractionDigits: 0, maximumFractionDigits: 4 }}
                      isInvalid={shown.costMix !== undefined}
                    >
                      <Label>Cache read</Label>
                      <NumberField.Group>
                        <NumberField.Input className="font-mono" />
                      </NumberField.Group>
                    </NumberField>
                  </div>
                ) : null}
                {shown.costMix !== undefined ? (
                  <p role="alert" className="text-danger text-sm">
                    {shown.costMix}
                  </p>
                ) : null}
              </div>
            </fieldset>
          ) : null}
          <fieldset className="min-w-0 px-4 pb-4">
            <legend className={legend}>Members, in fallback order</legend>
            <div className="flex flex-col gap-3">
              <MemberList
                members={draft.members}
                cooling={coolingRefs}
                successRates={successRates}
                onReorder={(members) => set({ members })}
                onRemove={(ref) => set({ members: draft.members.filter((m) => m !== ref) })}
              />
              {shown.members !== undefined ? (
                <p role="alert" className="text-danger text-sm">
                  {shown.members}
                </p>
              ) : null}
              <AddCombo
                label="Add member"
                placeholder="An alias, or provider/model"
                sections={options}
                onAdd={addMember}
                error={memberError}
                onInputChange={() => setMemberError(undefined)}
              />
              {draft.kind !== "transcription" ? (
                <NumberField
                  value={draft.attemptTimeout ?? Number.NaN}
                  onChange={(v) => set({ attemptTimeout: Number.isNaN(v) ? null : v })}
                  minValue={1}
                  maxValue={300}
                  step={1}
                  isInvalid={shown.attemptTimeout !== undefined}
                >
                  <Label>Time per member</Label>
                  <NumberField.Group>
                    <NumberField.Input className="font-mono" placeholder="No limit" />
                  </NumberField.Group>
                  <Description>
                    Seconds before the next member takes over: to the first token of a stream, or to the full answer.
                    The last member has no limit.
                  </Description>
                  <FieldError>{shown.attemptTimeout}</FieldError>
                </NumberField>
              ) : null}
            </div>
          </fieldset>
          <fieldset className="min-w-0 px-4 pb-4">
            <legend className={legend}>Capabilities</legend>
            <div className="flex flex-col gap-4">
              <div className="flex flex-col gap-2">
                <TagGroup
                  aria-label="Capabilities"
                  onRemove={(keys) => set({ capabilities: draft.capabilities.filter((c) => !keys.has(c)) })}
                >
                  <Label>Advertised</Label>
                  <TagGroup.List
                    items={draft.capabilities.map((c) => ({ id: c }))}
                    renderEmptyState={() => <span className="text-muted text-sm">None advertised.</span>}
                  >
                    {(c) => (
                      <Tag id={c.id} className="font-mono text-xs">
                        {c.id}
                      </Tag>
                    )}
                  </TagGroup.List>
                </TagGroup>
                <AddCombo
                  label="Add capability"
                  sections={[
                    {
                      title: "Suggested",
                      items: CAPABILITY_SUGGESTIONS.filter((c) => !draft.capabilities.includes(c)),
                    },
                  ]}
                  onAdd={(c) => {
                    if (!draft.capabilities.includes(c)) set({ capabilities: [...draft.capabilities, c] });
                    return true;
                  }}
                />
              </div>
              <NumberField
                value={draft.contextWindow ?? Number.NaN}
                onChange={(v) => set({ contextWindow: Number.isNaN(v) ? null : v })}
                minValue={1}
                step={1}
                isInvalid={shown.contextWindow !== undefined}
              >
                <Label>Context window</Label>
                <NumberField.Group>
                  <NumberField.Input className="font-mono" placeholder="From the models" />
                </NumberField.Group>
                <Description>Tokens. Leave empty to use what the members report.</Description>
                <FieldError>{shown.contextWindow}</FieldError>
              </NumberField>
            </div>
          </fieldset>
        </Form>
        <div className="flex flex-col gap-4 lg:sticky lg:top-4">
          <ChainPreview
            nodes={nodes}
            targets={preview.chain?.length}
            cost={preview.cost}
            error={preview.error}
            isLoading={preview.isLoading}
          />
          {original !== undefined ? <AliasTraffic name={original} /> : null}
          {original !== undefined && aliasSummary ? (
            <section className="bg-surface border-border flex flex-col gap-3 rounded-sm border p-4">
              <SectionLabel
                aside={
                  <Link href={`/logs?alias=${encodeURIComponent(original)}`} className="text-xs">
                    View logs
                  </Link>
                }
              >
                Last 24 hours
              </SectionLabel>
              <dl className="grid grid-cols-3 gap-3">
                <div className="flex flex-col gap-1">
                  <dt className="label-caps text-muted">Actual</dt>
                  <dd className="font-mono text-sm tabular-nums">{formatCost(aliasSummary.actual_cost_usd)}</dd>
                </div>
                <div className="flex flex-col gap-1">
                  <dt className="label-caps text-muted">At list price</dt>
                  <dd className="font-mono text-sm tabular-nums">{formatCost(aliasSummary.equivalent_cost_usd)}</dd>
                </div>
                <div className="flex flex-col gap-1">
                  <dt className="label-caps text-muted">Saved</dt>
                  <dd className="font-mono text-sm tabular-nums">{formatCost(aliasSummary.saving_usd)}</dd>
                </div>
              </dl>
              {aliasUnpriced > 0 ? (
                <p className="text-muted text-xs tabular-nums">
                  {aliasUnpriced} {aliasUnpriced === 1 ? "request" : "requests"} unpriced
                </p>
              ) : null}
            </section>
          ) : null}
        </div>
      </div>
      <AlertDialog.Backdrop
        isOpen={blocker.status === "blocked"}
        onOpenChange={(open) => {
          if (!open) blocker.reset?.();
        }}
      >
        <AlertDialog.Container size="sm">
          <AlertDialog.Dialog>
            <AlertDialog.Header>
              <AlertDialog.Icon status="warning" />
              <AlertDialog.Heading>Discard unsaved changes?</AlertDialog.Heading>
            </AlertDialog.Header>
            <AlertDialog.Body className="text-muted text-sm">
              If you leave this editor, your changes will be lost.
            </AlertDialog.Body>
            <AlertDialog.Footer>
              <Button size="sm" variant="secondary" onPress={blocker.reset}>
                Keep editing
              </Button>
              <Button size="sm" variant="danger" onPress={blocker.proceed}>
                Discard changes
              </Button>
            </AlertDialog.Footer>
          </AlertDialog.Dialog>
        </AlertDialog.Container>
      </AlertDialog.Backdrop>
      {original !== undefined ? (
        <ConfirmDelete
          title={`Delete ${original}?`}
          isOpen={confirmDelete}
          isPending={remove.isPending}
          onCancel={() => {
            setConfirmDelete(false);
            remove.reset();
          }}
          onConfirm={() => remove.mutate({ path: { name: original } })}
          body={
            remove.error ? (
              <p role="alert" className="text-danger">
                {errorMessage(remove.error)}
              </p>
            ) : (
              <p>Requests for this alias will fail. Keys and aliases that use it must be changed first.</p>
            )
          }
        />
      ) : null}
    </div>
  );
}
