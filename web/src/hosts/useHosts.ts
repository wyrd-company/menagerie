import { useCallback, useEffect, useRef, useState } from "react";
import { listHosts } from "../api/client.ts";
import type { Hosts } from "../api/types.ts";

export function useHosts(screen: string) {
  const [data, setData] = useState<Hosts | null>(null);
  const [error, setError] = useState<string | null>(null);
  const requested = useRef(0);
  const applied = useRef(0);
  const polling = useRef(false);
  const invalidate = useCallback(() => {
    applied.current = requested.current;
  }, []);
  const refresh = useCallback(() => {
    const current = ++requested.current;
    const abort = new AbortController();
    const timeout = window.setTimeout(() => abort.abort(), 15_000);
    return listHosts(abort.signal)
      .then(
        (result) => {
          if (current > applied.current) {
            applied.current = current;
            setData(result);
            setError(null);
          }
        },
        (e: unknown) => {
          if (current <= applied.current) return;
          applied.current = current;
          setError(
            abort.signal.aborted
              ? "Hosts did not answer. Try again."
              : e instanceof Error
                ? e.message
                : String(e),
          );
        },
      )
      .finally(() => window.clearTimeout(timeout));
  }, []);

  useEffect(() => {
    void refresh();
    const whenVisible = () => {
      if (document.visibilityState !== "visible" || polling.current) return;
      polling.current = true;
      void refresh().finally(() => {
        polling.current = false;
      });
    };
    const timer = window.setInterval(whenVisible, 5_000);
    document.addEventListener("visibilitychange", whenVisible);
    return () => {
      invalidate();
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", whenVisible);
    };
  }, [screen, refresh, invalidate]);

  return { data, error, refresh };
}
