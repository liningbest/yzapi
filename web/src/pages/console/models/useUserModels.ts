import { useQuery } from '@tanstack/react-query';
import { userApi } from '@/api';

// Refetch the authorized catalog on entry or focus. A visible tab also
// follows server-side refreshes, without starting upstream discovery.
export function useUserModels() {
  return useQuery({
    queryKey: ['user', 'models'],
    queryFn: userApi.models,
    staleTime: 0,
    refetchOnWindowFocus: true,
    refetchInterval: 60000,
  });
}
