import { useState } from "react";

import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { api } from "@/lib/api";
import { useT } from "@/lib/i18n";
import type { DestinationId, KeyTestResult } from "@/lib/types";

const RESULT_KEY = {
  accepted: "keyTest.accepted",
  rejected: "keyTest.rejected",
  could_not_connect: "keyTest.unreachable",
} as const;

/** "Test this key": says what will happen, sends the test only on the
 *  operator's press, then reports what came back. */
export function KeyTestDialog({
  id,
  name,
  onClose,
}: Readonly<{ id: DestinationId; name: string; onClose: () => void }>) {
  const t = useT();
  const [running, setRunning] = useState(false);
  const [result, setResult] = useState<KeyTestResult["result"] | null>(null);
  const [error, setError] = useState("");

  const start = async () => {
    setRunning(true);
    setResult(null);
    setError("");
    try {
      setResult((await api.testStreamKey(id)).result);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setRunning(false);
    }
  };

  return (
    <Dialog open onOpenChange={(next) => !next && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{t("keyTest.title", { name })}</DialogTitle>
          <DialogDescription>{t("keyTest.explain")}</DialogDescription>
        </DialogHeader>
        <p className="text-xs text-muted-foreground">{t("keyTest.limits")}</p>
        <p role="status" className="text-sm font-medium">
          {running && t("keyTest.running")}
          {result && t(RESULT_KEY[result])}
          {error}
        </p>
        <DialogFooter>
          <Button variant="ghost" onClick={onClose}>
            {t(result || error ? "common.close" : "common.cancel")}
          </Button>
          <Button onClick={() => void start()} disabled={running}>
            {t("keyTest.start")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
