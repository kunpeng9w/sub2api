import { apiClient } from '../client'

export async function getEgressPolicy(): Promise<{ claude_egress_enabled: boolean; strict_proxy_binding: boolean; official_domains: string[] }> {
  const { data } = await apiClient.get('/admin/accounts/egress-policy')
  return data
}
