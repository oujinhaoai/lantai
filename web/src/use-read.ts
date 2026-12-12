import { useEffect, useState } from "react";
import { api, isSessionError } from "./api";

export function useRead<T>(path: string, expire: (error: unknown) => void) {
  const [retry, setRetry] = useState(0);
  const [state, setState] = useState<{
    key: string;
    data?: T;
    error?: unknown;
  }>({ key: "" });
  const key = `${path}|${retry}`;
  useEffect(() => {
    const controller = new AbortController();
    api<T>(path, { signal: controller.signal })
      .then((data) => {
        if (!controller.signal.aborted) setState({ key, data });
      })
      .catch((error) => {
        if (!controller.signal.aborted) {
          if (isSessionError(error)) expire(error);
          else setState({ key, error });
        }
      });
    return () => controller.abort();
  }, [path, retry, key, expire]);
  return {
    data: state.key === key ? state.data : undefined,
    error: state.key === key ? state.error : undefined,
    reload: () => setRetry((n) => n + 1),
  };
}
