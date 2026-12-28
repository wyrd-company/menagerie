import { useCallback, useEffect, useRef, useState } from "react";
import { ApiError, listCredentials, readTemplateAddress } from "../api/client.ts";
import type { Credentials } from "../api/types.ts";

const message = (e: unknown) => (e instanceof ApiError ? e.message : String(e));

/** Show the catalog at once and only trust host restrictions from a read after the credential check. */
export function useCredentialCatalog<T>(list: () => Promise<T>, loadOnMount = true) {
  const [items, setItems] = useState<T | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [credentials, setCredentials] = useState<Credentials | null>(null);
  const [credentialsError, setCredentialsError] = useState<string | null>(null);
  const [checking, setChecking] = useState(false);
  const generation = useRef(0);
  const presented = useRef(false);
  const invalidate = useCallback(() => ++generation.current, []);
  const load = useCallback(
    ({ keepCatalog = false } = {}) => {
      const current = invalidate();
      let verified = false;
      void Promise.resolve().then(() => {
        if (current === generation.current) setChecking(true);
      });
      const initial =
        keepCatalog && presented.current
          ? Promise.resolve()
          : list().then(
              (value) => {
                if (current !== generation.current || verified) return;
                presented.current = true;
                setItems(value);
                setCredentials(null);
                setError(null);
              },
              (e: unknown) => {
                if (current === generation.current && !verified) setError(message(e));
              },
            );
      const refresh = listCredentials()
        .then(async (checked) => {
          if (current !== generation.current) return;
          const value = await list();
          if (current !== generation.current) return;
          presented.current = true;
          verified = true;
          setItems(value);
          setCredentials(checked);
          setCredentialsError(null);
          setError(null);
        })
        .catch((e: unknown) => {
          if (current !== generation.current) return;
          setCredentialsError(message(e));
        })
        .finally(() => {
          if (current === generation.current) setChecking(false);
        });
      return Promise.all([initial, refresh]);
    },
    [list, invalidate],
  );
  useEffect(() => {
    if (loadOnMount) void load();
    return () => {
      invalidate();
    };
  }, [load, loadOnMount, invalidate]);
  return { items, setItems, error, credentials, credentialsError, checking, load };
}

export function hostsLackingCredential(names: string[], credentials: Credentials | null) {
  return credentials ? names.filter((name) => !credentials.unavailableOn.includes(name)) : [];
}

/** How long typing pauses before an address is read. */
const READ_AFTER_MS = 300;

/**
 * The Git URL the template service reads from address, the URL a
 * template's credential has to fit: "" while none is read, with why the
 * address could not be read, if it could not, and whether a reading of
 * this address is still to come.
 */
export function useTemplateURL(address: string): {
  url: string;
  error: string | null;
  pending: boolean;
} {
  const [read, setRead] = useState<{ address: string; url: string; error: string | null }>({
    address: "",
    url: "",
    error: null,
  });
  const wanted = address.trim();
  useEffect(() => {
    if (wanted === "") return;
    let current = true;
    const timer = setTimeout(() => {
      readTemplateAddress(wanted).then(
        (url) => current && setRead({ address: wanted, url, error: null }),
        (e: unknown) => current && setRead({ address: wanted, url: "", error: message(e) }),
      );
    }, READ_AFTER_MS);
    return () => {
      current = false;
      clearTimeout(timer);
    };
  }, [wanted]);
  // A reading of another address is no reading of this one.
  if (wanted === "") return { url: "", error: null, pending: false };
  return read.address === wanted
    ? { url: read.url, error: read.error, pending: false }
    : { url: "", error: null, pending: true };
}
