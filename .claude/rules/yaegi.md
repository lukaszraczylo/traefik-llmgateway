---
paths:
  - "*.go"
  - "tools/yaegi-check/**"
---

# Code that Traefik interprets

Traefik runs the root package under Yaegi. Compiled tests do not see these faults:

- `return f()` with several results arrives as zero values. Assign the results, then return them.
- Do not use generics, generic standard library functions, `atomic.Bool` or range over an int.
- `errors.As` panics on a type of this package. Use a type assertion. `errors.Is` with a compiled sentinel works.
- A comma-ok assertion of a compiled value to an interface of this package returns `ok=false`.
- Two empty struct types compare equal. Give each context key type a field, for example `struct{ _ byte }`.
- A call of a variadic function through a struct field panics with two or more variadic arguments. Use a method.
- Do not use named results. A direct call of a package function reuses the result slot of its call site: a loop, or a single result stored in a global, a field or a captured variable, sees the previous value. Declare locals and return them.
- A comma-ok miss (type assertion or map index) writes only `ok`. `v, _ := x.(T)` in a loop keeps the previous value, and `v, _ = x.(T)` keeps what `v` holds. Declare `var v T` in the loop body, then use `v, _ =`. `if` and `switch` init statements have the same fault.
- A closure shares a loop variable between all iterations. Copy the variable in the loop body.

`audit_yaegi_test.go` refuses these forms.

Add a probe to `tools/yaegi-check` for each new request path, and assert its result. Run `make yaegi-check`. After a change on
the scoring path, also run `make yaegi-bench` on an idle machine: a loaded Mac fails the 2000 decisions/s gate.
