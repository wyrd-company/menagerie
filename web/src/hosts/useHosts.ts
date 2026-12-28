import { useCallback, useEffect, useRef, useState } from "react";
import { listHosts } from "../api/client.ts";
import type { Hosts } from "../api/types.ts";

export function useHosts(screen: string) {
  const [data, setData] = useState<Hosts | null>(null);
  const [error, setError] = useState<string | null>(null);
  const read = useRef(0);

  const invalidate = useCallback(() => ++read.current, []);
  const refresh = useCallback(() => {
    const current = invalidate();
    return listHosts().then(
      (result) => {
        if (read.current === current) {
          setData(result);
          setError(null);
        }
      },
      (e: unknown) => {
        if (read.current === current) setError(e instanceof Error ? e.message : String(e));
      },
    );
  }, [invalidate]);

  useEffect(() => {
    void refresh();
    const whenVisible = () => {
      if (document.visibilityState === "visible") void refresh();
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
