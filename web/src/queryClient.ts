import { QueryClient } from '@tanstack/react-query';

export const queryClient = new QueryClient({
  defaultOptions: {
    queries: { retry: false, refetchOnWindowFocus: false, staleTime: 10_000 },
    mutations: { retry: false },
  },
});

/** Cancel in-flight requests and drop all cached server state on logout / account switch. */
export function clearSessionCache() {
  void queryClient.cancelQueries();
  queryClient.clear();
}
