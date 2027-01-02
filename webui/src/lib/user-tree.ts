import { sortThenSlice } from '@/lib/table-sort'
import type { SortSpec } from '@/lib/table-sort'

export const UNASSIGNED = 'unassigned'

export interface TreeNode<G, U> {
  key: string
  name: string
  /** null for the node that holds the users without a group. */
  group: G | null
  users: U[]
}

interface Named {
  name: string
}

/** Puts each user under every group it belongs to; users without a group go under a last `unassigned` node. */
export function userTree<G extends Named, U extends Named & { groups: string[] }>(groups: readonly G[], users: readonly U[]): TreeNode<G, U>[] {
  const nodes = new Map<string, TreeNode<G, U>>()
  const node = (name: string, group: G | null): TreeNode<G, U> => {
    let n = nodes.get(name)
    if (!n) {
      n = { key: `group:${name}`, name, group, users: [] }
      nodes.set(name, n)
    }
    return n
  }
  for (const g of groups) node(g.name, g)
  const loose: U[] = []
  for (const u of users) {
    if (u.groups.length === 0) loose.push(u)
    else for (const name of u.groups) node(name, null).users.push(u)
  }
  const out = [...nodes.values()]
  if (loose.length > 0) out.push({ key: UNASSIGNED, name: UNASSIGNED, group: null, users: loose })
  return out
}

/** Keeps a group whose name matches with all its users, else only its matching users. */
export function filterTree<G, U extends Named>(tree: readonly TreeNode<G, U>[], needle: string): TreeNode<G, U>[] {
  if (needle === '') return [...tree]
  const hit = (name: string): boolean => name.toLowerCase().includes(needle)
  return tree.flatMap((n) => {
    if (hit(n.name)) return [n]
    const users = n.users.filter((u) => hit(u.name))
    return users.length > 0 ? [{ ...n, users }] : []
  })
}

/** Sorts groups among themselves and users inside their group; `unassigned` stays last. */
export function sortTree<G extends Named, U extends object>(tree: readonly TreeNode<G, U>[], sort: SortSpec | null): TreeNode<G, U>[] {
  if (!sort) return [...tree]
  const sorted = <T extends object>(rows: T[]): T[] => sortThenSlice(rows, sort, Math.max(1, rows.length), 0)
  const real = tree.filter((n) => n.group !== null)
  const byGroup = new Map(real.map((n) => [n.group as G, n]))
  const ordered = sorted([...byGroup.keys()]).map((g) => byGroup.get(g) as TreeNode<G, U>)
  return [...ordered, ...tree.filter((n) => n.group === null)].map((n) => ({ ...n, users: sorted(n.users) }))
}

/** Splits off the users with no request today; an unknown count is never idle. */
export function splitIdle<U extends { requests: number | null }>(users: readonly U[]): { active: U[]; idle: U[] } {
  const active: U[] = []
  const idle: U[] = []
  for (const u of users) (u.requests === 0 ? idle : active).push(u)
  return { active, idle }
}
