type Entry = Record<string, unknown>

export function entryOf(value: unknown): Entry | undefined {
  return typeof value === 'object' && value !== null && !Array.isArray(value) ? (value as Entry) : undefined
}

export function listOf(value: unknown): string[] {
  return Array.isArray(value) ? value.filter((v): v is string => typeof v === 'string') : []
}

/**
 * inlineUser is a user's running entry, only where it is certain: a users file
 * overrides an inline user of the same name, and the admin API does not send the file.
 */
export function inlineUser(users: unknown, name: string): Entry | undefined {
  const section = entryOf(users)
  if (!section || section.file || !Array.isArray(section.inline)) return undefined
  return section.inline.map(entryOf).find((user) => user?.name === name)
}
