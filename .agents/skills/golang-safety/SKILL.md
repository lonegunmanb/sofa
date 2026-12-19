---
name: "golang-safety"
description: "Defensive Go production coding for sofa covering ONLY runtime safety traps that .golangci.yml linters do not catch: typed-nil interfaces, defensive slice/map copies, append backing-array aliasing, bare type assertions, silent integer narrowing, defer-in-loop resource leaks, and nil-map panics."
compatibility: "Requires go on PATH."
metadata:
  source: "Distilled from samber/cc-skills-golang@golang-safety for sofa (zero overlap with .golangci.yml)"
---

# Defensive Go Safety for `sofa` Production Code

Prevent runtime panics, silent state corruption, and resource leaks that our `.golangci.yml` linters (`govet`, `staticcheck`, `errcheck`, `bodyclose`, `nilerr`, `errorlint`, `noctx`, `durationcheck`) **cannot** catch.

## 7 Rules Linters Miss

1. **Never return a typed-nil pointer as an interface.**
   Returning `var h *Impl = nil` through an interface return type produces `(type=*Impl, value=nil)`, which evaluates `!= nil` at the caller and panics on dereference. Return bare `nil` explicitly whenever no implementation is active.

2. **Defensively copy slices and maps at state/cache boundaries.**
   Never expose internal `[]T` or `map[K]V` references from caches, snapshots, or Actor state — and never store caller-owned slices/maps without cloning. Use `slices.Clone` / `maps.Clone` (or deep clone for nested structs) so caller mutations cannot silently corrupt shared state.

3. **Prevent `append` backing-array aliasing.**
   `b := append(a, x)` reuses `a`'s backing array whenever `cap(a) > len(a)`, silently overwriting shared elements. When deriving an independent slice, force a fresh allocation via full slice expression `append(a[:len(a):len(a)], x)` or `slices.Concat`.

4. **Always use comma-ok type assertions (`forcetypeassert` is off).**
   Never write bare `v := x.(T)` on untrusted or polymorphic interfaces; always use `v, ok := x.(T)` and handle `!ok` explicitly. For reflection, prefer `reflect.TypeAssert[T](v)` over `v.Interface().(T)`.

5. **Guard integer narrowing and signed/unsigned conversions.**
   Converting `uint64` (epochs, generations, byte sizes, counts) to `int`/`int32`, or negative `int` to `uint64`, wraps silently without error. Check bounds (e.g. `n < 0`, `u > math.MaxInt`) before casting.

6. **Never `defer` cleanup inside a loop.**
   `defer` runs at *function* exit, not loop iteration — opening files, locks, or resources inside a loop with `defer` accumulates handles until the loop finishes. Extract the per-iteration body into a small helper function so `defer` runs on every iteration.

7. **Guard nil-map writes and zero-value structs.**
   Writing to a `nil` map panics at runtime (`m[k] = v`). Either require explicit construction (`New*`) or lazy-initialize before write (`if r.m == nil { r.m = make(...) }`) so zero-value structs cannot panic.
