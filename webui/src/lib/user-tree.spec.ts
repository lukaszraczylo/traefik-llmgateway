import { describe, expect, it } from 'vitest'

import { filterTree, sortTree, splitIdle, UNASSIGNED, userTree } from '@/lib/user-tree'

const groups = [{ name: 'home' }, { name: 'empty' }]
const users = [
  { name: 'zed', groups: ['home'] },
  { name: 'amy', groups: ['home', 'extra'] },
  { name: 'solo', groups: [] as string[] },
]
const shape = (t: ReturnType<typeof userTree<(typeof groups)[number], (typeof users)[number]>>) =>
  t.map((n) => [n.name, n.users.map((u) => u.name)])

describe('userTree', () => {
  it('lists every group, repeats a multi-group user and puts unassigned last', () => {
    expect(shape(userTree(groups, users))).toEqual([
      ['home', ['zed', 'amy']],
      ['empty', []],
      ['extra', ['amy']],
      [UNASSIGNED, ['solo']],
    ])
  })

  it('filters by user name and keeps all users of a matching group', () => {
    const tree = userTree(groups, users)
    expect(shape(filterTree(tree, 'amy'))).toEqual([
      ['home', ['amy']],
      ['extra', ['amy']],
    ])
    expect(shape(filterTree(tree, 'home'))).toEqual([['home', ['zed', 'amy']]])
  })

  it('sorts groups and their users, with unassigned still last', () => {
    expect(shape(sortTree(userTree(groups, users), { key: 'name', direction: 'asc' }))).toEqual([
      ['empty', []],
      ['home', ['amy', 'zed']],
      ['extra', ['amy']],
      [UNASSIGNED, ['solo']],
    ])
  })
})

describe('splitIdle', () => {
  it('folds only a known zero, never an unknown count', () => {
    const { active, idle } = splitIdle([{ requests: 3 }, { requests: 0 }, { requests: null }])
    expect(active).toEqual([{ requests: 3 }, { requests: null }])
    expect(idle).toEqual([{ requests: 0 }])
  })
})
