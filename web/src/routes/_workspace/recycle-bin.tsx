import { createFileRoute, useNavigate } from "@tanstack/react-router";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useState } from "react";
import {
  Alert, Box, Button, Chip, CircularProgress, Dialog, DialogActions, DialogContent,
  DialogContentText, DialogTitle, MenuItem, TextField, Typography
} from "@mui/material";
import { Lock, Search } from "lucide-react";
import { ConnectError, Code } from "@connectrpc/connect";
import type { DeletedKey } from "@/gen/api";
import { configApi } from "@/api";
import { toAppError } from "@/api/transport";
import { invalidateConfig, useRecycleList } from "@/components/RecycleToast";
import { fmtAbsolute, toDate } from "@/lib/time";
import { useTranslation } from "@/i18n";
import { ground, ink, sp, font, state, hairline } from "@/styles/tokens";

export const Route = createFileRoute("/_workspace/recycle-bin")({ component: RecycleBinPage });

function RecycleBinPage() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const qc = useQueryClient();
  const query = useRecycleList();
  const [needle, setNeedle] = useState("");
  const [environment, setEnvironment] = useState("");
  const [sort, setSort] = useState("expiry");
  const [now, setNow] = useState(Date.now());
  const [selected, setSelected] = useState<{ entry: DeletedKey; action: "restore" | "purge" } | null>(null);
  const [conflict, setConflict] = useState(false);
  const [notice, setNotice] = useState("");
  useEffect(() => {
    const timer = window.setInterval(() => setNow(Date.now()), 30_000);
    return () => window.clearInterval(timer);
  }, []);
  const expiry = (e: DeletedKey) => toDate(e.expiresAt)?.getTime() ?? 0;
  const entries = query.data?.entries ?? [];
  const groups = useMemo(() => {
    const groups = new Map<string, DeletedKey[]>();
    const list = entries.filter(e => (!environment || e.environment === environment) &&
      [e.namespace, e.environment, e.key].some(v => v.toLowerCase().includes(needle.trim().toLowerCase())))
      .sort((a, b) => sort === "expiry" ? expiry(a) - expiry(b) :
        (toDate(b.deletedAt)?.getTime() ?? 0) - (toDate(a.deletedAt)?.getTime() ?? 0));
    for (const e of list) {
      const key = `${e.namespace} / ${e.environment}`;
      groups.set(key, [...(groups.get(key) ?? []), e]);
    }
    return groups;
  }, [entries, environment, needle, sort]);
  const mutation = useMutation({
    mutationFn: async (target: { entry: DeletedKey; action: "restore" | "purge" }) => {
      if (target.action === "restore") await configApi.restoreDeletedKey(target.entry);
      else await configApi.purgeDeletedKey(target.entry);
    },
    onSuccess: (_, target) => {
      invalidateConfig(qc, target.entry);
      setSelected(null);
      setNotice(target.action === "restore" ? t("recycle.restored", { key: target.entry.key, version: target.entry.version }) : t("recycle.purged", { key: target.entry.key }));
    },
    onError: (err, target) => {
      invalidateConfig(qc, target.entry);
      if (target.action === "restore" && ConnectError.from(err).code === Code.AlreadyExists) setConflict(true);
    },
  });
  const open = (entry: DeletedKey, action: "restore" | "purge") => {
    mutation.reset();
    setConflict(action === "restore" && entry.conflicts);
    setSelected({ entry, action });
  };
  const close = () => { if (!mutation.isPending) setSelected(null); };
  const toCurrent = (entry: DeletedKey) => { setSelected(null); void navigate({ to: "/edit", search: { ns: entry.namespace, env: entry.environment, key: entry.key } }); };
  function remaining(e: DeletedKey) {
    const minutes = Math.ceil((expiry(e) - now) / 60_000);
    if (minutes <= 0) return t("recycle.expiring");
    if (minutes < 60) return t("recycle.minutes", { count: minutes });
    const h = Math.ceil(minutes / 60);
    const d = Math.floor(h / 24);
    return d ? t("recycle.daysHours", { days: d, hours: h % 24 }) : t("recycle.hours", { count: h });
  }
  const filteredCount = [...groups.values()].reduce((n, v) => n + v.length, 0);
  return <Box sx={{ flex: 1, minWidth: 0, overflow: "auto", p: { xs: sp[3], md: sp[5] } }}>
    <Box sx={{ display: "flex", gap: sp[2], alignItems: "center", justifyContent: "space-between", flexWrap: "wrap", mb: sp[3] }}>
      <Box><Typography variant="h5" component="h1">{t("recycle.title")} <Chip label={entries.length} size="small" /></Typography>
        <Typography sx={{ color: ink.muted, fontSize: 13, mt: sp[1] }}>{t("recycle.subtitle")}</Typography></Box>
      <Button variant="outlined" onClick={() => navigate({ to: "/" })}>{t("recycle.back")}</Button>
    </Box>
    <Alert severity="info" sx={{ mb: sp[3] }}>{t("recycle.policy")}</Alert>
    {notice && <Alert severity="success" onClose={() => setNotice("")} sx={{ mb: sp[2] }}>{notice}</Alert>}
    <Box sx={{ display: "grid", gridTemplateColumns: { xs: "1fr 1fr", sm: "minmax(0, 1fr) 150px 150px" }, gap: sp[2], mb: sp[2] }}>
      <TextField size="small" placeholder={t("recycle.search")} aria-label={t("recycle.search")} value={needle} onChange={e => setNeedle(e.target.value)} sx={{ gridColumn: { xs: "1/-1", sm: "auto" } }} slotProps={{ input: { startAdornment: <Search size={16} /> }, htmlInput: { "aria-label": t("recycle.search") } }} />
      <TextField select size="small" label={t("recycle.environment")} slotProps={{ select: { displayEmpty: true }, inputLabel: { shrink: true } }} value={environment} onChange={e => setEnvironment(e.target.value)}>
        <MenuItem value="">{t("recycle.all")}</MenuItem>{[...new Set(entries.map(e => e.environment))].sort().map(e => <MenuItem value={e} key={e}>{e}</MenuItem>)}
      </TextField>
      <TextField select size="small" label={t("recycle.sort")} value={sort} onChange={e => setSort(e.target.value)}>
        <MenuItem value="expiry">{t("recycle.sortExpiry")}</MenuItem><MenuItem value="deleted">{t("recycle.sortDeleted")}</MenuItem>
      </TextField>
    </Box>
    {query.isPending && <CircularProgress size={24} aria-label={t("recycle.loading")} />}
    {query.isError && <Alert severity="error" action={<Button onClick={() => query.refetch()}>{t("recycle.retry")}</Button>}>{t("recycle.listFailed", { message: toAppError(query.error).message })}</Alert>}
    {query.isSuccess && <>
      <Typography sx={{ color: ink.muted, fontSize: 12 }}>{t("recycle.showing", { count: filteredCount, total: entries.length })}</Typography>
      {!filteredCount && <Box sx={{ border: hairline, borderRadius: 2, textAlign: "center", my: sp[3], p: sp[5], color: ink.muted }}>{t(entries.length ? "recycle.noMatch" : "recycle.empty")}</Box>}
      {[...groups].map(([group, items]) => <Box key={group} sx={{ mt: sp[3] }}>
        <Typography sx={{ fontWeight: 600, mb: sp[1], fontFamily: font.mono }}>{group}</Typography>
        <Box sx={{ border: hairline, borderRadius: 2, overflow: "hidden" }}>
          <Box sx={{ display: { xs: "none", md: "grid" }, gridTemplateColumns: "minmax(0,1.5fr) minmax(0,1fr) minmax(0,1fr) 150px", gap: sp[2], bgcolor: ground.mist, p: sp[2], color: ink.muted, fontSize: 12 }}>
            <span>{t("recycle.keyVersion")}</span><span>{t("recycle.deletedBy")}</span><span>{t("recycle.remaining")}</span><span>{t("recycle.actions")}</span>
          </Box>
          {items.map(e => <Box key={e.deletionId} data-recycle-id={e.deletionId} data-recycle-namespace={e.namespace} data-recycle-environment={e.environment} data-recycle-key={e.key} sx={{ display: "grid", gridTemplateColumns: { xs: "minmax(0,1fr) minmax(0,1fr)", md: "minmax(0,1.5fr) minmax(0,1fr) minmax(0,1fr) 150px" }, gap: sp[2], alignItems: "center", p: sp[2], borderTop: hairline, overflowWrap: "anywhere" }}>
            <Box sx={{ gridColumn: { xs: "1/-1", md: "auto" }, minWidth: 0 }}>
              <Typography sx={{ fontFamily: font.mono, fontWeight: 600 }}>{e.isSecret && <Lock size={13} />} {e.key}</Typography>
              <Typography sx={{ color: ink.muted, fontSize: 12 }}>v{e.version} · {t("recycle.historyCount", { count: e.historyCount })}{e.isSecret ? " · ******" : ""}</Typography>
              {e.conflicts && <Typography sx={{ color: state.warning, fontSize: 12 }}>{t("recycle.conflictShort")}</Typography>}
            </Box>
            <Box><Typography sx={{ fontSize: 12 }}>{fmtAbsolute(e.deletedAt)}</Typography><Typography sx={{ fontSize: 12, color: ink.muted }}>{e.deletedBy}</Typography></Box>
            <Box><Chip size="small" label={remaining(e)} sx={{ bgcolor: expiry(e) - now < 86_400_000 ? state.warningSoft : ground.mist, color: expiry(e) - now < 86_400_000 ? state.warning : ink.body }} /><Typography sx={{ color: ink.muted, fontSize: 11 }}>{fmtAbsolute(e.expiresAt)}</Typography></Box>
            <Box sx={{ display: "flex", flexWrap: "wrap", gap: sp[1], gridColumn: { xs: "1/-1", md: "auto" } }}>
              <Button size="small" variant="contained" onClick={() => open(e, "restore")}>{t("recycle.restore")}</Button>
              <Button size="small" variant="outlined" color="error" sx={{ color: state.danger }} onClick={() => open(e, "purge")}>{t("recycle.purge")}</Button>
            </Box>
          </Box>)}
        </Box>
      </Box>)}
      <Typography sx={{ color: ink.muted, fontSize: 12, mt: sp[3] }}>{t("recycle.serverTime")}</Typography>
    </>}
    <Dialog open={Boolean(selected)} onClose={close} fullWidth maxWidth="xs" aria-labelledby="recycle-dialog-title">
      {selected && <>
        <DialogTitle id="recycle-dialog-title">{t(conflict ? "recycle.conflictTitle" : selected.action === "restore" ? "recycle.restoreTitle" : "recycle.purgeTitle")}</DialogTitle>
        <DialogContent>
          <DialogContentText>{t(conflict ? "recycle.conflictBody" : selected.action === "restore" ? "recycle.restoreBody" : "recycle.purgeBody", { version: selected.entry.version, count: selected.entry.historyCount })}</DialogContentText>
          <Box sx={{ bgcolor: ground.mist, border: hairline, borderRadius: 1, p: sp[3], mt: sp[2], overflowWrap: "anywhere" }}><Typography sx={{ fontFamily: font.mono }}>{selected.entry.namespace}/{selected.entry.environment}/{selected.entry.key}</Typography><Typography sx={{ fontSize: 12, color: ink.muted }}>v{selected.entry.version} · {t("recycle.historyCount", { count: selected.entry.historyCount })}{selected.entry.isSecret && " · ******"}</Typography></Box>
          {mutation.isError && !conflict && <Alert severity="error" sx={{ mt: sp[2] }}>{toAppError(mutation.error).message}</Alert>}
        </DialogContent>
        <DialogActions><Button autoFocus disabled={mutation.isPending} onClick={close}>{t("recycle.cancel")}</Button>
          {conflict ? <Button variant="contained" onClick={() => toCurrent(selected.entry)}>{t("recycle.inspect")}</Button> :
          <Button variant="contained" color={selected.action === "purge" ? "error" : "primary"} disabled={mutation.isPending} onClick={() => mutation.mutate(selected)}>{t(selected.action === "purge" ? "recycle.purge" : "recycle.confirmRestore")}</Button>}
        </DialogActions>
      </>}
    </Dialog>
  </Box>;
}
