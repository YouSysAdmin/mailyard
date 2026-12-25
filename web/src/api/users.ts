import api from './client'
import type { Project, User } from './types'

export interface CreateUserPayload {
  email: string
  password: string
  admin?: boolean
}

export interface UpdateUserPayload {
  password?: string
  admin?: boolean
  disabled?: boolean
  email_verified?: boolean
  // True hands the account to the owner of the address: the password is
  // replaced by the one sent along, or removed, and every other way in
  // goes with it.
  email_proven?: boolean
}

export interface LinkedIdentity {
  provider_id: string
  provider_name: string
  subject: string
  email: string
  created_at: string
  last_login_at: string
}

// Platform admin surface.
export const usersApi = {
  list: () => api.get<{ users: User[] }>('/admin/users/'),
  get: (id: string) => api.get<{ user: User }>(`/admin/users/${id}`),
  create: (payload: CreateUserPayload) => api.post<{ user: User }>('/admin/users/', payload),
  update: (id: string, payload: UpdateUserPayload) =>
    api.patch<{ user: User }>(`/admin/users/${id}`, payload),
  remove: (id: string) => api.delete(`/admin/users/${id}`),
  projects: (id: string) => api.get<{ projects: Project[] }>(`/admin/users/${id}/projects`),
  resetTOTP: (id: string) => api.delete<{ user: User }>(`/admin/users/${id}/2fa`),
  resetPasskeys: (id: string) => api.delete<{ removed: number }>(`/admin/users/${id}/passkeys`),
  identities: (id: string) =>
    api.get<{ identities: LinkedIdentity[] }>(`/admin/users/${id}/identities`),
  unlinkIdentity: (id: string, providerId: string) =>
    api.delete(`/admin/users/${id}/identities/${providerId}`),
  revokeSessions: (id: string) =>
    api.post<{ revoked: number }>(`/admin/users/${id}/revoke-sessions`),
}
