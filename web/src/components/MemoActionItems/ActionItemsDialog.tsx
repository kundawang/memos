import { useQueryClient } from "@tanstack/react-query";
import { Button, Checkbox, Dialog, Spinner } from "@usememos/ui";
import { CircleAlertIcon, QuoteIcon, SparklesIcon } from "lucide-react";
import { useEffect, useState } from "react";
import { aiServiceClient } from "@/connect";
import { memoKeys } from "@/hooks/useMemoQueries";
import { type ErrorInfo, getErrorInfo, getErrorMessage } from "@/lib/error";
import { toast } from "@/lib/toast";
import { cn } from "@/lib/utils";
import type { ActionItemCandidate } from "@/types/proto/api/ai_service_pb";
import type { Memo } from "@/types/proto/api/memo_service_pb";
import { type Translations, useTranslate } from "@/utils/i18n";

// Server ErrorInfo reasons for the action-item flow (mirror server/api).
const REASON_BAD_JSON = "AI_ACTION_ITEMS_BAD_JSON";
const REASON_EMPTY = "AI_ACTION_ITEMS_EMPTY";
const REASON_TOO_MANY = "AI_ACTION_ITEMS_TOO_MANY";
const REASON_INVALID = "AI_ACTION_ITEMS_INVALID_ITEM";
const REASON_INVALID_SELECTION = "ACTION_ITEMS_INVALID_SELECTION";
const REASON_CHANGED = "ACTION_ITEMS_MEMO_CHANGED";

type Phase = "loading" | "ready" | "error" | "conflict";

interface PreviewData {
  candidates: ActionItemCandidate[];
  version: string;
  truncated: boolean;
}

interface ActionItemsDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  memo: Memo;
}

interface Diagnostic {
  title: Translations;
  body: Translations | string;
  params?: Record<string, unknown>;
  excerpt?: string;
  tone: "danger" | "warning";
}

/**
 * The preview-and-confirm flow for AI-extracted action items.
 *
 * The dialog only reads the memo through the preview RPC; the memo is written
 * once, by the confirm RPC, and only when the server's version fingerprint
 * still matches. Broken/empty/over-limit model replies surface as inline
 * diagnostics with the server's issue metadata; a concurrent edit surfaces a
 * conflict that re-runs the preview.
 */
const ActionItemsDialog = ({ open, onOpenChange, memo }: ActionItemsDialogProps) => {
  const t = useTranslate();
  const queryClient = useQueryClient();

  const [phase, setPhase] = useState<Phase>("loading");
  const [preview, setPreview] = useState<PreviewData | null>(null);
  const [selected, setSelected] = useState<Set<number>>(new Set());
  const [diagnostic, setDiagnostic] = useState<Diagnostic | null>(null);
  const [confirmError, setConfirmError] = useState<string | null>(null);
  const [confirming, setConfirming] = useState(false);
  // Bumped by the retry/re-extract buttons to re-run the preview effect.
  const [reloadKey, setReloadKey] = useState(0);

  useEffect(() => {
    if (!open) {
      setPhase("loading");
      setPreview(null);
      setSelected(new Set());
      setDiagnostic(null);
      setConfirmError(null);
      setConfirming(false);
      return;
    }
    let cancelled = false;
    setPhase("loading");
    setDiagnostic(null);
    setConfirmError(null);

    void (async () => {
      try {
        const response = await aiServiceClient.extractActionItems({ memo: memo.name });
        if (cancelled) return;
        const candidates = response.candidates ?? [];
        setPreview({ candidates, version: response.version, truncated: response.truncated });
        setSelected(new Set(candidates.map((_, index) => index)));
        setPhase("ready");
      } catch (error) {
        if (cancelled) return;
        setDiagnostic(describeDiagnostic(getErrorInfo(error), error, t));
        setPhase("error");
      }
    })();

    return () => {
      cancelled = true;
    };
    // t is stable from useTranslate; reloadKey drives explicit retries.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, memo.name, reloadKey]);

  const toggleCandidate = (index: number, checked: boolean) => {
    setSelected((previous) => {
      const next = new Set(previous);
      if (checked) next.add(index);
      else next.delete(index);
      return next;
    });
  };

  const allSelected = preview !== null && preview.candidates.length > 0 && selected.size === preview.candidates.length;
  const someSelected = selected.size > 0 && !allSelected;

  const toggleAll = (checked: boolean) => {
    if (!preview) return;
    setSelected(checked ? new Set(preview.candidates.map((_, index) => index)) : new Set());
  };

  const handleConfirm = async () => {
    if (!preview || selected.size === 0 || confirming) return;
    setConfirming(true);
    setConfirmError(null);
    try {
      const items = [...selected].sort((a, b) => a - b).map((index) => ({ text: preview.candidates[index].text }));
      const response = await aiServiceClient.confirmActionItems({
        memo: memo.name,
        version: preview.version,
        items,
      });
      // The server returns the updated memo; put it in the detail cache and
      // refetch collections so the card and detail view show the checklist.
      queryClient.setQueryData(memoKeys.detail(memo.name), response.memo);
      void queryClient.invalidateQueries({ queryKey: memoKeys.all });
      toast.add({ title: t("action-items.appended", { count: response.appendedCount }), type: "success" });
      onOpenChange(false);
    } catch (error) {
      const info = getErrorInfo(error);
      if (info?.reason === REASON_CHANGED) {
        setDiagnostic({
          title: "action-items.conflict-title",
          body: "action-items.conflict-description",
          tone: "warning",
        });
        setPhase("conflict");
      } else {
        setConfirmError(getErrorMessage(error, t("action-items.confirm-failed")));
      }
    } finally {
      setConfirming(false);
    }
  };

  const diagnosticText = diagnostic ? renderDiagnostic(diagnostic, t) : null;

  return (
    <Dialog.Root
      open={open}
      onOpenChange={(next) => {
        if (!confirming) onOpenChange(next);
      }}
    >
      <Dialog.Popup closeLabel={t("common.close")} className="w-[34rem] max-w-[calc(100vw-2rem)]">
        <Dialog.Title className="flex items-center gap-2">
          <SparklesIcon aria-hidden="true" className="mu-icon text-mu-primary" />
          {t("action-items.title")}
        </Dialog.Title>
        <Dialog.Description>{t("action-items.description")}</Dialog.Description>

        <div className="mt-3 flex max-h-[56vh] flex-col gap-2 overflow-y-auto pr-0.5">
          {phase === "loading" && (
            <div className="flex items-center justify-center gap-2 py-10 mu-body text-mu-text-secondary" role="status">
              <Spinner />
              {t("action-items.loading")}
            </div>
          )}

          {(phase === "error" || phase === "conflict") && diagnostic && diagnosticText && (
            <DiagnosticPanel tone={diagnostic.tone} title={diagnosticText.title} body={diagnosticText.body} excerpt={diagnostic.excerpt} />
          )}

          {phase === "ready" && preview && (
            <>
              {preview.truncated && (
                <p className="flex items-start gap-1.5 rounded-mu-sm bg-mu-hover/50 px-2.5 py-2 mu-caption text-mu-text-secondary">
                  <CircleAlertIcon aria-hidden="true" className="mu-icon-xs mt-px shrink-0" />
                  {t("action-items.truncated")}
                </p>
              )}
              {confirmError && (
                <p role="alert" className="rounded-mu-sm border border-mu-danger/40 bg-mu-danger/10 px-2.5 py-2 mu-caption text-mu-danger">
                  {confirmError}
                </p>
              )}
              <div className="flex items-center gap-2 px-1">
                <Checkbox
                  checked={allSelected}
                  indeterminate={someSelected}
                  onCheckedChange={(checked) => toggleAll(checked)}
                  aria-label={t("action-items.select-all")}
                />
                <span className="mu-label text-mu-text-secondary">{t("action-items.select-all")}</span>
                <span className="ml-auto mu-caption text-mu-text-secondary">
                  {t("action-items.selected-count", { selected: selected.size, total: preview.candidates.length })}
                </span>
              </div>
              {preview.candidates.map((candidate, index) => {
                const checked = selected.has(index);
                return (
                  <div
                    key={`${index}-${candidate.text}`}
                    className={cn(
                      "flex items-start gap-2.5 rounded-mu-md border p-2.5 transition-colors",
                      checked ? "border-mu-line bg-mu-surface" : "border-mu-line/60 bg-transparent opacity-70",
                    )}
                  >
                    <Checkbox
                      className="mt-0.5"
                      checked={checked}
                      onCheckedChange={(next) => toggleCandidate(index, next)}
                      aria-label={candidate.text}
                    />
                    <button
                      type="button"
                      className="flex min-w-0 flex-1 flex-col gap-1 text-left"
                      onClick={() => toggleCandidate(index, !checked)}
                    >
                      <span className="mu-body text-mu-text">{candidate.text}</span>
                      {candidate.sourceSnippet && (
                        <span className="flex items-start gap-1.5 mu-caption leading-relaxed text-mu-text-secondary">
                          <QuoteIcon aria-hidden="true" className="mu-icon-xs mt-0.5 shrink-0" />
                          <span className="min-w-0">{candidate.sourceSnippet}</span>
                        </span>
                      )}
                    </button>
                  </div>
                );
              })}
            </>
          )}
        </div>

        <Dialog.Footer>
          <Button variant="ghost" disabled={confirming} onClick={() => onOpenChange(false)}>
            {t("common.cancel")}
          </Button>
          {phase === "ready" && (
            <Button
              variant="primary"
              loading={confirming}
              loadingLabel={t("action-items.confirming")}
              disabled={selected.size === 0}
              onClick={() => void handleConfirm()}
            >
              {t("action-items.confirm", { count: selected.size })}
            </Button>
          )}
          {phase === "error" && (
            <Button variant="primary" onClick={() => setReloadKey((key) => key + 1)}>
              {t("action-items.retry")}
            </Button>
          )}
          {phase === "conflict" && (
            <Button variant="primary" onClick={() => setReloadKey((key) => key + 1)}>
              {t("action-items.re-extract")}
            </Button>
          )}
        </Dialog.Footer>
      </Dialog.Popup>
    </Dialog.Root>
  );
};

interface DiagnosticPanelProps {
  title: string;
  body: string;
  excerpt?: string;
  tone: "danger" | "warning";
}

const DiagnosticPanel = ({ title, body, excerpt, tone }: DiagnosticPanelProps) => (
  <div
    role="alert"
    className={cn(
      "flex flex-col gap-2 rounded-mu-md border p-3",
      tone === "warning" ? "border-mu-line bg-mu-hover/40" : "border-mu-danger/40 bg-mu-danger/10",
    )}
  >
    <div className={cn("flex items-center gap-2 mu-label", tone === "warning" ? "text-mu-text" : "text-mu-danger")}>
      <CircleAlertIcon aria-hidden="true" className="mu-icon-sm shrink-0" />
      {title}
    </div>
    <p className="mu-body text-mu-text-secondary">{body}</p>
    {excerpt && (
      <pre className="max-h-32 overflow-auto whitespace-pre-wrap break-words rounded-mu-sm border border-mu-line bg-mu-surface p-2 mu-caption text-mu-text-secondary">
        {excerpt}
      </pre>
    )}
  </div>
);

// describeDiagnostic maps the server's typed failure reason to a translated
// diagnostic and keeps the bounded raw excerpt for bad-JSON replies.
function describeDiagnostic(info: ErrorInfo | undefined, error: unknown, t: ReturnType<typeof useTranslate>): Diagnostic {
  const reason = info?.reason;
  const metadata = info?.metadata ?? {};
  switch (reason) {
    case REASON_BAD_JSON:
      return {
        title: "action-items.error-bad-json-title",
        body: "action-items.error-bad-json-description",
        excerpt: metadata.raw_excerpt || undefined,
        tone: "danger",
      };
    case REASON_EMPTY:
      return { title: "action-items.error-empty-title", body: "action-items.error-empty", tone: "danger" };
    case REASON_TOO_MANY:
      return {
        title: "action-items.error-too-many-title",
        body: "action-items.error-too-many",
        params: { received: metadata.received ?? "?", limit: metadata.limit ?? "10" },
        tone: "danger",
      };
    case REASON_INVALID:
    case REASON_INVALID_SELECTION:
      return { title: "action-items.error-invalid-title", body: "action-items.error-invalid", tone: "danger" };
    case REASON_CHANGED:
      return { title: "action-items.conflict-title", body: "action-items.conflict-description", tone: "warning" };
    default:
      return { title: "action-items.error-generic-title", body: getErrorMessage(error, t("action-items.preview-failed")), tone: "danger" };
  }
}

function renderDiagnostic(diagnostic: Diagnostic, t: ReturnType<typeof useTranslate>): { title: string; body: string } {
  return {
    title: t(diagnostic.title as Translations),
    body:
      typeof diagnostic.body === "string" && diagnostic.body.startsWith("action-items.")
        ? t(diagnostic.body as Translations, diagnostic.params)
        : (diagnostic.body as string),
  };
}

export default ActionItemsDialog;
