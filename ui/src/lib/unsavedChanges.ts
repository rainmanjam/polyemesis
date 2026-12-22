import { useEffect } from "react";

/* Which forms on screen hold edits that have not been saved. A form says so
 * while it is mounted; components/UnsavedChangesGuard asks before a navigation
 * or a reload would throw them away. */
const holding = new Set<symbol>();

export const hasUnsavedChanges = () => holding.size > 0;

export function useUnsavedChanges(dirty: boolean) {
  useEffect(() => {
    if (!dirty) return;
    const key = Symbol("unsaved");
    holding.add(key);
    return () => {
      holding.delete(key);
    };
  }, [dirty]);
}
