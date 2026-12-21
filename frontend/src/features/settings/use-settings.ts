import { zodResolver } from "@hookform/resolvers/zod";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { useForm } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { getSettings, updateSettings, type SettingsSnapshotDTO } from "@/features/settings/settings-api";
import { settingsSchema, toSettingsDTO, toSettingsForm, type SettingsForm } from "@/features/settings/settings-model";
import { ApiError } from "@/shared/api/client";

export function useSettings() {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const settingsQuery = useQuery({ queryKey: ["settings"], queryFn: getSettings, staleTime: 0, refetchOnWindowFocus: true });
  const latest = settingsQuery.data;
  const [{ snapshot, revision }, setBase] = useState({ snapshot: latest, revision: latest?.revision });
  const form = useForm<SettingsForm>({ resolver: zodResolver(settingsSchema), shouldFocusError: false });
  const { isDirty } = form.formState;

  // A background refresh may replace a pristine form, never a draft or its revision.
  if (!isDirty && latest && latest !== snapshot) setBase({ snapshot: latest, revision: latest.revision });
  useEffect(() => {
    if (snapshot) form.reset(toSettingsForm(snapshot.config));
  }, [form, snapshot]);

  async function acceptSnapshot(saved: SettingsSnapshotDTO, credentialRevision?: string) {
    await queryClient.cancelQueries({ queryKey: ["settings"] });
    const next = queryClient.setQueryData<SettingsSnapshotDTO>(["settings"], saved);
    if (credentialRevision === undefined) {
      setBase({ snapshot: next, revision: saved.revision });
    } else {
      // A credential-only write advances the revision, not the global form's
      // baseline. Never rebase a draft across another administrator's edit.
      setBase((base) => base.revision === credentialRevision ? { ...base, revision: saved.revision } : base);
    }
    queryClient.setQueryData(["settings", "muse-runtime"], saved.museRuntime);
    void queryClient.invalidateQueries({ queryKey: ["system-info"] });
    void queryClient.invalidateQueries({ queryKey: ["muse-registration-options"] });
  }

  const updateMutation = useMutation({
    gcTime: 0,
    networkMode: "always",
    mutationFn: ({ revision, values }: { revision: string; values: SettingsForm }) => updateSettings(revision, toSettingsDTO(values)),
    onSuccess: async (saved) => {
      await acceptSnapshot(saved);
      toast.success(t(saved.restartRequired.length ? "settings.savedRestart" : "settings.saved"));
    },
    onError: (error) => {
      if (error instanceof ApiError && error.status === 409) void settingsQuery.refetch();
      toast.error(error instanceof Error ? error.message : t("errors.generic"));
    },
  });
  const stale = isDirty && revision !== latest?.revision;
  return {
    form, snapshot, settingsQuery, stale, acceptSnapshot,
    saving: updateMutation.isPending,
    save: (values: SettingsForm) => {
      if (revision !== undefined && !stale && isDirty && !updateMutation.isPending) {
        updateMutation.mutate({ revision, values }, { onSettled: updateMutation.reset });
      }
    },
    reset: () => {
      if (latest && latest !== snapshot) setBase({ snapshot: latest, revision: latest.revision });
      else form.reset();
    },
  };
}
