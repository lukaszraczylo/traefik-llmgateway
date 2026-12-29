import type { AdminTargetsResponse } from '@/types/api'

export type TargetKind = 'mcp' | 'agent'

/** The "mcp/{name}" or "agent/{name}" id that the targetcaller totals expect. */
export function composeTargetId(kind: TargetKind, name: string): string {
  return `${kind}/${name}`
}

/**
 * The `target` hash param resolved: a usable ref, 'pending' while targets load, or a notice (unknown or
 * ambiguous name).
 */
export type TargetRefResolution =
  | { kind: 'ref'; ref: string; name: string }
  | { kind: 'pending' }
  | { kind: 'notice'; message: string }

/** Mirrors Go parseTargetRef: split at the first "/". Null for a bare name or unknown prefix. */
function parsePrefixedTargetRef(raw: string): { kind: TargetKind; name: string } | null {
  const cut = raw.indexOf('/')
  if (cut === -1) return null
  const prefix = raw.slice(0, cut)
  const name = raw.slice(cut + 1)
  if (name === '' || (prefix !== 'mcp' && prefix !== 'agent')) return null
  return { kind: prefix, name }
}

/**
 * A prefixed ref passes unchecked. A bare name resolves only when exactly one MCP server or agent has it:
 * the API rejects bare names with 400.
 */
export function resolveTargetRef(raw: string, targets: Pick<AdminTargetsResponse, 'mcpServers' | 'agents'> | null): TargetRefResolution {
  const prefixed = parsePrefixedTargetRef(raw)
  if (prefixed) return { kind: 'ref', ref: composeTargetId(prefixed.kind, prefixed.name), name: prefixed.name }

  if (targets === null) return { kind: 'pending' }

  const inMcp = targets.mcpServers.some((t) => t.name === raw)
  const inAgents = targets.agents.some((t) => t.name === raw)
  if (inMcp && inAgents) {
    return { kind: 'notice', message: `"${raw}" matches both an MCP server and an agent — use "mcp/${raw}" or "agent/${raw}" to pick one.` }
  }
  if (inMcp) return { kind: 'ref', ref: composeTargetId('mcp', raw), name: raw }
  if (inAgents) return { kind: 'ref', ref: composeTargetId('agent', raw), name: raw }
  return { kind: 'notice', message: `No MCP server or agent named "${raw}" is configured.` }
}

/**
 * ParsedTargetCallerId is one targetcaller row's `id`
 * ("mcp/fetch/alice" — AdminTotalsResponse's own doc comment) split into
 * its three parts.
 */
export interface ParsedTargetCallerId {
  kind: string
  target: string
  caller: string
}

/** Never throws: a missing part comes back as "". */
export function parseTargetCallerId(id: string): ParsedTargetCallerId {
  const first = id.indexOf('/')
  if (first === -1) return { kind: '', target: '', caller: id }
  const kind = id.slice(0, first)
  const rest = id.slice(first + 1)
  const second = rest.indexOf('/')
  if (second === -1) return { kind, target: rest, caller: '' }
  return { kind, target: rest.slice(0, second), caller: rest.slice(second + 1) }
}
