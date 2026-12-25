import api from './client'
import type { Stylesheet } from './types'

export const stylesheetsApi = {
  // Every stylesheet, by name. One answer ends early once it carries
  // enough CSS, so this asks again from where it ended.
  list: async () => {
    const all: Stylesheet[] = []
    for (;;) {
      const { data } = await api.get<{ stylesheets: Stylesheet[]; total: number }>(
        '/stylesheets/',
        { params: { offset: all.length } },
      )
      const page = data.stylesheets ?? []
      all.push(...page)
      if (page.length === 0 || all.length >= data.total) return all
    }
  },
  get: (id: string) => api.get<{ stylesheet: Stylesheet }>(`/stylesheets/${id}`),
  create: (payload: { name: string; css: string }) =>
    api.post<{ stylesheet: Stylesheet }>('/stylesheets/', payload),
  update: (id: string, payload: { name: string; css: string }) =>
    api.put<{ stylesheet: Stylesheet }>(`/stylesheets/${id}`, payload),
  remove: (id: string) => api.delete(`/stylesheets/${id}`),
}
