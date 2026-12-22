import { useEffect, useRef } from "react";
import { useBlocker } from "react-router";
import { ConfirmDestructive } from "@/components/ConfirmDestructive";
import { useT } from "@/lib/i18n";
import { hasUnsavedChanges } from "@/lib/unsavedChanges";

/** Asks before unsaved edits are thrown away: on any change of page or of
 *  ?tab= (links, buttons, Back), and through the browser's own prompt on reload
 *  or close. One per router, and it needs a data router: useBlocker does not
 *  work under <BrowserRouter>. */
export function UnsavedChangesGuard() {
  const t = useT();
  const blocker = useBlocker(
    ({ currentLocation, nextLocation }) =>
      hasUnsavedChanges() &&
      (currentLocation.pathname !== nextLocation.pathname || currentLocation.search !== nextLocation.search),
  );
  const blocked = blocker.state === "blocked";
  // The dialog closes itself after confirming. That close must not reset a
  // navigation which is already going ahead: Back completes asynchronously, and
  // a reset blocker would stop it a second time.
  const leaving = useRef(false);
  useEffect(() => {
    if (blocked) leaving.current = false;
  }, [blocked]);

  useEffect(() => {
    const warn = (e: BeforeUnloadEvent) => {
      if (!hasUnsavedChanges()) return;
      e.preventDefault();
      // Still what Chrome before 119 reads.
      e.returnValue = "";
    };
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, []);

  return (
    <ConfirmDestructive
      open={blocked}
      onOpenChange={(open) => {
        if (!open && !leaving.current) blocker.reset?.();
      }}
      tone="caution"
      subject={{ unnamed: true }}
      title={t("save.leaveTitle")}
      description={t("save.leaveBody")}
      confirmLabel={t("common.discard")}
      onConfirm={() => {
        leaving.current = true;
        blocker.proceed?.();
      }}
    />
  );
}
