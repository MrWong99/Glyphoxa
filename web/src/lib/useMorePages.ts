import { useCallback, useEffect, useRef, useState } from "react";

// Lightweight cursor-pagination companion for a standard finite page-1 Connect
// `useQuery` (#831). Keeping page 1 on `useQuery` preserves existing
// `invalidateMethodQueries` (`cardinality: "finite"`), `writeNodeToList`, and
// `planningStream` cache keys while letting screens fetch additional pages on
// demand via the active Transport.
//
// When `resetKey` changes (e.g., after a campaign/thread switch or a page-1
// refetch following a mutation), loaded extra pages drop synchronously on the
// same render without waiting for an effect.

type PagerState<TPage> = {
  key: string | number;
  pages: TPage[];
  nextToken: string | null;
  error: unknown;
};

export function useMorePages<TPage>({
  firstToken,
  resetKey,
  fetchPage,
}: {
  /** Page 1's nextPageToken from the primary useQuery. */
  firstToken: string | undefined;
  /** Changing this key resets accumulated extra pages and invalidates in-flight loads. */
  resetKey: string | number;
  /** Fetches one subsequent page given its opaque cursor token. */
  fetchPage: (pageToken: string) => Promise<{ page: TPage; nextPageToken: string }>;
}) {
  const [state, setState] = useState<PagerState<TPage>>({
    key: resetKey,
    pages: [],
    nextToken: null,
    error: null,
  });
  const [loading, setLoading] = useState(false);

  const genRef = useRef(0);
  const inFlightRef = useRef(false);
  const lastKeyRef = useRef(resetKey);
  if (lastKeyRef.current !== resetKey) {
    lastKeyRef.current = resetKey;
    genRef.current++;
    inFlightRef.current = false;
  }

  useEffect(() => {
    return () => {
      genRef.current++;
      inFlightRef.current = false;
    };
  }, []);

  const active = state.key === resetKey;
  const extraPages = active ? state.pages : [];
  const nextToken = active && state.nextToken !== null ? state.nextToken : (firstToken ?? "");
  const loadMoreError = active ? state.error : null;
  const loadingMore = active ? loading : false;
  const hasMore = nextToken !== "";

  const fetchRef = useRef(fetchPage);
  fetchRef.current = fetchPage;

  const loadMore = useCallback(async () => {
    if (!nextToken || inFlightRef.current) return;
    const gen = genRef.current;
    const key = resetKey;
    inFlightRef.current = true;
    setLoading(true);
    setState((prev) =>
      prev.key === key ? { ...prev, error: null } : { key, pages: [], nextToken: null, error: null },
    );
    try {
      const res = await fetchRef.current(nextToken);
      if (genRef.current !== gen) return;
      setState((prev) => {
        const basePages = prev.key === key ? prev.pages : [];
        return {
          key,
          pages: [...basePages, res.page],
          nextToken: res.nextPageToken,
          error: null,
        };
      });
    } catch (err) {
      if (genRef.current !== gen) return;
      setState((prev) => ({
        key,
        pages: prev.key === key ? prev.pages : [],
        nextToken: prev.key === key ? prev.nextToken : null,
        error: err,
      }));
    } finally {
      if (genRef.current === gen) {
        inFlightRef.current = false;
        setLoading(false);
      }
    }
  }, [nextToken, resetKey]);

  return {
    extraPages,
    hasMore,
    loadingMore,
    loadMoreError,
    loadMore,
  };
}

/** Merges items across pages keeping first occurrence of each id. */
export function dedupeById<T extends { id: string }>(items: readonly T[]): T[] {
  const seen = new Set<string>();
  const out: T[] = [];
  for (const item of items) {
    if (seen.has(item.id)) continue;
    seen.add(item.id);
    out.push(item);
  }
  return out;
}
