export interface Target<F> {
  form: F
  /** What the form held before an existing entry's settings replaced it. */
  draft: F | null
}

/** retarget follows the typed name: `current` is that entry's running config, or undefined for a new name. */
export function retarget<F>(target: Target<F>, current: unknown, fromConfig: (current: unknown) => F): Target<F> {
  if (current !== undefined) return { form: fromConfig(current), draft: target.draft ?? target.form }
  return target.draft ? { form: target.draft, draft: null } : target
}
