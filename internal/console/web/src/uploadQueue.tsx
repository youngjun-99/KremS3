// Browser-side upload queue (PUT /api/object per file). Lives above the pages
// so switching tabs neither loses progress nor orphans running requests.
import { createContext, useCallback, useContext, useEffect, useMemo, useReducer, useRef, type ReactNode } from "react";
import { ApiError, putObject } from "./api";
import { checkUpload, UPLOAD_CONCURRENCY, uploadKey, type UploadRejection } from "./upload";

export type UploadStatus = "queued" | "uploading" | "done" | "error" | "canceled" | "rejected";

export interface UploadItem {
  id: number;
  bucket: string;
  key: string;
  file: File;
  size: number;
  loaded: number;
  status: UploadStatus;
  error: unknown;
  rejection: UploadRejection | null;
}

interface QueueApi {
  items: UploadItem[];
  enqueue: (bucket: string, prefix: string, files: File[]) => void;
  cancel: (id: number) => void;
  clearFinished: () => void;
}

const QueueContext = createContext<QueueApi>(null!);

export function isActive(i: UploadItem): boolean {
  return i.status === "queued" || i.status === "uploading";
}

export function UploadQueueProvider({ children }: { children: ReactNode }) {
  const itemsRef = useRef<UploadItem[]>([]);
  const aborts = useRef(new Map<number, () => void>());
  const nextId = useRef(1);
  const [, rerender] = useReducer((x: number) => x + 1, 0);

  const patch = useCallback((id: number, p: Partial<UploadItem>) => {
    itemsRef.current = itemsRef.current.map((i) => (i.id === id ? { ...i, ...p } : i));
    rerender();
  }, []);

  const pump = useCallback(() => {
    let running = itemsRef.current.filter((i) => i.status === "uploading").length;
    for (const item of itemsRef.current) {
      if (running >= UPLOAD_CONCURRENCY) break;
      if (item.status !== "queued") continue;
      running++;
      patch(item.id, { status: "uploading", loaded: 0 });
      const { promise, abort } = putObject(item.bucket, item.key, item.file, (loaded) =>
        patch(item.id, { loaded }),
      );
      aborts.current.set(item.id, abort);
      promise
        .then(() => patch(item.id, { status: "done", loaded: item.size }))
        .catch((err: unknown) => {
          const canceled = err instanceof ApiError && err.code === "aborted";
          patch(item.id, canceled ? { status: "canceled" } : { status: "error", error: err });
        })
        .finally(() => {
          aborts.current.delete(item.id);
          pump();
        });
    }
  }, [patch]);

  const enqueue = useCallback(
    (bucket: string, prefix: string, files: File[]) => {
      const added = files.map((file): UploadItem => {
        const rejection = checkUpload(file.size);
        return {
          id: nextId.current++,
          bucket,
          key: uploadKey(prefix, file.name),
          file,
          size: file.size,
          loaded: 0,
          status: rejection ? "rejected" : "queued",
          error: null,
          rejection,
        };
      });
      itemsRef.current = [...itemsRef.current, ...added];
      rerender();
      pump();
    },
    [pump],
  );

  const cancel = useCallback(
    (id: number) => {
      const item = itemsRef.current.find((i) => i.id === id);
      if (!item) return;
      if (item.status === "uploading") aborts.current.get(id)?.();
      else if (item.status === "queued") patch(id, { status: "canceled" });
    },
    [patch],
  );

  const clearFinished = useCallback(() => {
    itemsRef.current = itemsRef.current.filter(isActive);
    rerender();
  }, []);

  const items = itemsRef.current;
  const anyActive = items.some(isActive);

  // leaving the page would cut running uploads off
  useEffect(() => {
    if (!anyActive) return;
    const onUnload = (e: BeforeUnloadEvent) => {
      e.preventDefault();
    };
    window.addEventListener("beforeunload", onUnload);
    return () => window.removeEventListener("beforeunload", onUnload);
  }, [anyActive]);

  const value = useMemo(() => ({ items, enqueue, cancel, clearFinished }), [items, enqueue, cancel, clearFinished]);
  return <QueueContext.Provider value={value}>{children}</QueueContext.Provider>;
}

export function useUploadQueue() {
  return useContext(QueueContext);
}
