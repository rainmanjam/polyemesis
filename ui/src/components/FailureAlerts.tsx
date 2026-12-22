import { useEffect, useRef, useState } from "react";
import { Link } from "react-router";
import { TriangleAlert, X } from "lucide-react";
import { Button } from "@/components/ui/button";
import { useLiveData } from "@/hooks/useLiveData";
import { alertPref, newFailures, playAlertSound, showBrowserNotification } from "@/lib/failureAlerts";
import { useT } from "@/lib/i18n";
import type { DestStatus, DestinationId } from "@/lib/types";

type Alerted = { id: DestinationId; name: string; sourceId: DestStatus["sourceId"] };

/** The shell's announcement of a destination that has just failed: a notice,
 *  a mark on the tab title, and the sound and browser notification where the
 *  operator has turned them on. Mounted once, in AppLayout. */
export function FailureAlerts() {
  const t = useT();
  const { status } = useLiveData();
  const seen = useRef(new Map<DestinationId, boolean>());
  // Announced, not yet recovered and not dismissed.
  const [alerted, setAlerted] = useState<Alerted[]>([]);
  const title = t("failAlert.title");

  useEffect(() => {
    if (!status) return;
    const { failed, fresh } = newFailures(seen.current, status);
    const stillFailed = new Set(failed.map((i) => i.destinationId));
    const rows = new Map((status.destinations ?? []).map((d) => [d.id, d]));
    const added = fresh.map((i) => {
      const id = i.destinationId as DestinationId;
      return { id, name: i.subject, sourceId: rows.get(id)?.sourceId };
    });
    setAlerted((prev) => {
      // A row missing from the list has not recovered: switching programme
      // re-reads only that programme's rows. It is gone when its own
      // programme's status no longer lists it.
      const kept = prev.filter((a) =>
        rows.has(a.id) ? stillFailed.has(a.id) : a.sourceId !== status.source?.id,
      );
      return added.length === 0 && kept.length === prev.length ? prev : [...kept, ...added];
    });
    if (added.length === 0) return;
    if (alertPref("sound")) playAlertSound();
    if (alertPref("notify")) showBrowserNotification(title, added.map((a) => a.name).join(", "));
  }, [status, title]);

  const marked = alerted.length > 0;
  useEffect(() => {
    if (!marked) return;
    const base = document.title;
    document.title = `(!) ${base}`;
    return () => {
      document.title = base;
    };
  }, [marked]);

  // The region is always mounted: one that appears together with its text is
  // not reliably read out.
  return (
    <div role="alert" data-testid="failure-alert-region">
      {marked && (
        <div
          data-testid="failure-alert"
          className="flex items-center gap-2 border-b border-down/40 bg-down-dim px-3 py-1.5 text-sm text-down"
        >
          <TriangleAlert aria-hidden className="h-4 w-4 shrink-0" />
          <span className="min-w-0 flex-1 break-words">
            {t("failAlert.failed", { names: alerted.map((a) => a.name).join(", ") })}
          </span>
          <Link to="/" className="shrink-0 underline">
            {t("failAlert.view")}
          </Link>
          <Button variant="ghost" size="icon-sm" aria-label={t("failAlert.dismiss")} onClick={() => setAlerted([])}>
            <X />
          </Button>
        </div>
      )}
    </div>
  );
}
