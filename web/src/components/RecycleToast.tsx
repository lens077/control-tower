import { createContext, useContext, useRef, useState, type ReactNode } from "react";
import { Button, Alert, Snackbar, Box, Chip } from "@mui/material";
import { useMutation, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { Link, useRouterState } from "@tanstack/react-router";
import { Trash2 } from "lucide-react";
import type { DeletedKey } from "@/gen/api";
import { configApi } from "@/api";
import { toAppError } from "@/api/transport";
import { useAuthState } from "@/providers/AuthProvider";
import { useTranslation } from "@/i18n";
import { ground, ink, sp, state, hairline } from "@/styles/tokens";

export function useRecycleList() {
  const { isAuthenticated } = useAuthState();
  return useQuery({
    queryKey: ["deletedKeys"],
    queryFn: ({ signal }) => configApi.listDeletedKeys(signal),
    enabled: isAuthenticated,
    refetchInterval: 60_000,
    retry: false,
  });
}

export function invalidateConfig(qc: QueryClient, target: { namespace: string; environment: string; key: string }) {
  void qc.invalidateQueries({ queryKey: ["listKeys"] });
  void qc.invalidateQueries({ queryKey: ["listNamespaces"] });
  void qc.invalidateQueries({ queryKey: ["deletedKeys"] });
  void qc.invalidateQueries({ queryKey: ["getKey", target.namespace, target.environment, target.key] });
  void qc.invalidateQueries({ queryKey: ["listRevisions", target.namespace, target.environment, target.key] });
}

const ToastContext = createContext<{ showDeleted: (entry: DeletedKey) => void } | null>(null);
export function useRecycleToast() {
  const ctx = useContext(ToastContext);
  if (!ctx) throw new Error("missing recycle toast provider");
  return ctx;
}

export function RecycleToastProvider({ children }: { children: ReactNode }) {
  const { t } = useTranslation();
  const qc = useQueryClient();
  const [deleted, setDeleted] = useState<DeletedKey | null>(null);
  const latestDeletion = useRef<string | null>(null);
  const dismiss = () => { latestDeletion.current = null; setDeleted(null); setMessage(null); };
  const [message, setMessage] = useState<{ text: string; error?: boolean } | null>(null);
  const restore = useMutation({
    mutationFn: (entry: DeletedKey) => configApi.restoreDeletedKey(entry),
    onSuccess: (result, entry) => {
      invalidateConfig(qc, entry);
      if (latestDeletion.current !== entry.deletionId) return;
      latestDeletion.current = null;
      setDeleted(null);
      setMessage({ text: t("recycle.restored", { key: entry.key, version: result.entry?.version ?? entry.version }) });
    },
    onError: (error, entry) => {
      invalidateConfig(qc, entry);
      if (latestDeletion.current !== entry.deletionId) return;
      latestDeletion.current = null;
      setDeleted(null);
      setMessage({ text: t("recycle.undoFailed", { message: toAppError(error).message }), error: true });
    },
  });
  return (
    <ToastContext.Provider value={{ showDeleted: (entry) => { latestDeletion.current = entry.deletionId; setMessage(null); setDeleted(entry); } }}>
      {children}
      <Snackbar
        key={deleted?.deletionId ?? message?.text ?? "closed"}
        open={Boolean(deleted || message)}
        autoHideDuration={restore.isPending ? null : 10_000}
        resumeHideDuration={10_000}
        anchorOrigin={{ vertical: "bottom", horizontal: "right" }}
        onClose={(_, reason) => { if (reason !== "clickaway" && !restore.isPending) { dismiss(); } }}
      >
        <Alert
          severity={message?.error ? "error" : "success"}
          role="status"
          variant="outlined"
          sx={{ bgcolor: ground.cloud, width: "100%", alignItems: "center", overflowWrap: "anywhere" }}
          action={deleted ? <Box sx={{ display: "flex", alignItems: "center", gap: sp[1] }}>
            <Button size="small" disabled={restore.isPending} onClick={() => restore.mutate(deleted)}>{t("recycle.undo")}</Button>
            <Button size="small" disabled={restore.isPending} onClick={dismiss}>{t("recycle.close")}</Button>
          </Box> : <Button size="small" onClick={() => setMessage(null)}>{t("recycle.close")}</Button>}
        >
          {deleted ? t("recycle.moved", { key: deleted.key }) : message?.text}
        </Alert>
      </Snackbar>
    </ToastContext.Provider>
  );
}

export function RecycleNav() {
  const { t } = useTranslation();
  const list = useRecycleList();
  const path = useRouterState({ select: s => s.location.pathname });
  const current = path === "/recycle-bin";
  return <Box sx={{ flexShrink: 0, borderTop: hairline, px: sp[2], py: sp[1] }}>
    <Button component={Link} to="/recycle-bin" aria-current={current ? "page" : undefined}
      startIcon={<Trash2 size={16} />}
      sx={{ justifyContent: "flex-start", width: "100%", color: current ? state.active : ink.body, bgcolor: current ? state.activeSoft : "transparent", gap: sp[1] }}>
      {t("recycle.title")}
      {list.isSuccess && <Chip label={list.data.entries.length} size="small" sx={{ ml: "auto" }} />}
    </Button>
  </Box>;
}
