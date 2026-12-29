import { computed, ref, watch, type ComputedRef, type Ref } from 'vue'

import { isValidName, isValidUserName } from '@/lib/snippets'

/** GrantTargetKind — named to avoid colliding with lib/target-columns.ts's own unrelated TargetKind ('mcp' | 'agent'). */
export type GrantTargetKind = 'group' | 'user'

export interface UseTargetPicker {
  targetKind: Ref<GrantTargetKind>
  targetName: Ref<string>
  /** Every configured name for the CURRENT targetKind — groupNames() while 'group', userNames() while 'user'. */
  targetNames: ComputedRef<string[]>
  /**
   * auth.go has two name rules: a group name follows NAME_PATTERN, a user name only needs to be
   * non-empty.
   */
  nameValid: ComputedRef<boolean>
  snippetLabel: ComputedRef<string>
}

/**
 * State for the "target kind, then group or user name" picker. `groupNames` and `userNames` are getters
 * so that a changed prop stays reactive.
 */
export function useTargetPicker(groupNames: () => string[], userNames: () => string[]): UseTargetPicker {
  const targetKind = ref<GrantTargetKind>('group')
  const targetName = ref('')

  watch(targetKind, () => (targetName.value = ''), { flush: 'sync' })

  const targetNames = computed(() => (targetKind.value === 'group' ? groupNames() : userNames()))

  const nameValid = computed(() => (targetKind.value === 'group' ? isValidName(targetName.value.trim()) : isValidUserName(targetName.value)))

  const snippetLabel = computed(() =>
    targetKind.value === 'group' ? 'Paste into middleware.yaml' : `Merge into ${targetName.value}’s users.json line`,
  )

  return { targetKind, targetName, targetNames, nameValid, snippetLabel }
}
