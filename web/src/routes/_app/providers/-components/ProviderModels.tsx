import { Copy } from "@gravity-ui/icons";
import { Button, Skeleton, toast } from "@heroui/react";
import { useQuery } from "@tanstack/react-query";

import { getProviderModelsOptions } from "../../../../client/@tanstack/react-query.gen";
import { SectionLabel } from "../../../../components/page-header/PageHeader";
import { errorMessage } from "../../../../lib/api";

/** Known model refs for one configured provider, each with a copy action. */
export function ProviderModels({ name }: { name: string }) {
  const query = useQuery(getProviderModelsOptions({ path: { name } }));
  const models = query.data?.models;

  const copy = async (ref: string) => {
    try {
      if (!navigator.clipboard?.writeText) {
        toast.danger("Clipboard is unavailable.");
        return;
      }
      await navigator.clipboard.writeText(ref);
      toast.success(`Copied ${ref}`);
    } catch (e) {
      toast.danger(errorMessage(e));
    }
  };

  return (
    <section className="bg-surface border-border flex flex-col gap-3 rounded-sm border p-4">
      <SectionLabel
        aside={
          models && models.length > 0 ? (
            <span className="text-muted font-mono text-xs tabular-nums">{models.length}</span>
          ) : undefined
        }
      >
        Models
      </SectionLabel>
      {query.isError ? (
        <p className="text-danger text-sm" role="alert">
          {errorMessage(query.error)}
        </p>
      ) : models ? (
        models.length === 0 ? (
          <p className="text-muted text-sm">No models known for this provider yet.</p>
        ) : (
          <ul
            aria-label="Models"
            className="border-border divide-separator max-h-72 divide-y overflow-y-auto rounded-sm border"
          >
            {models.map((ref) => (
              <li key={ref} className="flex items-center justify-between gap-3 px-3 py-1.5">
                <span className="min-w-0 truncate font-mono text-[13px]">{ref}</span>
                <Button isIconOnly size="sm" variant="ghost" aria-label={`Copy ${ref}`} onPress={() => void copy(ref)}>
                  <Copy aria-hidden="true" className="size-4" />
                </Button>
              </li>
            ))}
          </ul>
        )
      ) : (
        <Skeleton className="h-20 w-full" />
      )}
    </section>
  );
}
