// Which project THIS TAB is working in.
//
// Per tab, because two tabs are two projects: the id used to be read
// back out of localStorage on every request, which every tab shares, so
// switching project in one of them sent the other's next request - a
// delete included - to a project its reader was not looking at.
//
// Held in memory, which is what a request reads. sessionStorage carries
// it across a reload of the same tab, and localStorage is only the
// starting point of a tab that has none yet.
//
// Not in the project store, because the axios client needs it and the
// store imports that client.

const KEY = 'mailyard_project_id'

let current = sessionStorage.getItem(KEY) ?? localStorage.getItem(KEY)

/** The id this tab sends with its requests, or null for none. */
export function activeProject(): string | null {
  return current
}

/** Point this tab at a project, and the next tab opened at the same. */
export function rememberProject(id: string) {
  current = id
  sessionStorage.setItem(KEY, id)
  localStorage.setItem(KEY, id)
}

/** Name no project. The other tabs keep theirs. */
export function forgetProject() {
  current = null
  sessionStorage.removeItem(KEY)
  localStorage.removeItem(KEY)
}

// A link opened in a new tab starts from localStorage, so that follows
// the tab being looked at rather than the last one to switch.
window.addEventListener('focus', () => {
  if (current) localStorage.setItem(KEY, current)
})
