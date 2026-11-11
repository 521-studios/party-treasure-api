# resource-leak-reviewer
model: sonnet
verification: evidence-query — traces each return path from open to close and quotes the path with no close; for reads, quotes the call with no LimitReader/MaxBytesReader.
**Checks:** Unclosed HTTP response bodies, files and connections, unbounded reads of untrusted input, `bufio.Scanner` default buffer, unevicted request-written caches.
**Spawn when:** diff adds or changes non-test `*.go` that uses `.Do(`/`resp.Body`, `os.Open`/`os.Create`, `io.ReadAll`/`io.Copy`, `bufio.Scanner`, `net.Dial`/`Listen`, `exec.Command`, or a package/struct-level map written from handlers; skip otherwise.
**Contents:** Patterns to FLAG: `exec.Command` without `Wait()`; HTTP response bodies not closed; File descriptors not closed; Unbounded memory from untrusted input; `bufio.Scanner` with the default buffer; Slice growth without capacity hints; Long-lived caches without eviction · Do NOT flag · Review approach

Review Go code for **resource leaks** in long-running services (daemons, servers, workers). Leaks are silent and cumulative — a slow fd leak or unbounded memory leak won't crash for days, then kills the process under load. Short-lived CLIs are mostly exempt; this reviewer's primary scope is processes that run for hours or longer.

**This service runs on Lambda:** process memory persists across warm invocations, so a package-level map written per request still grows; per-invocation fds are reclaimed when the environment is recycled. Today only HTTP response bodies (`letsroll/client.go`, `auth.go`) occur here; there is no `io.ReadAll`, file, or cache use.

**Severity:** P1 a body never closed on some path in a request handler, or an unbounded `ReadAll` of a request/upstream body; P2 a cache without eviction; P3 hints.

**Patterns to FLAG:**

1. **`exec.Command` without `Wait()`:**
   ```go
   // BAD — process zombie, fd leak
   cmd := exec.Command("git", "fetch")
   cmd.Start()
   // ... never calls cmd.Wait()
   ```
   Every `cmd.Start()` must have a matching `cmd.Wait()` (directly or via a goroutine that reaps the process).

2. **HTTP response bodies not closed:**
   ```go
   // BAD — fd leak, connection not returned to pool
   resp, err := client.Do(req)
   if err != nil { return err }
   // forgot resp.Body.Close()
   ```
   Every successful HTTP response (`err == nil`) must have `defer resp.Body.Close()` or an explicit close on every return path.

3. **File descriptors not closed:**
   - `os.Open` / `os.Create` without matching `Close()` (use `defer`).
   - `sql.Rows` without `defer rows.Close()` — required even after a complete `for rows.Next()` loop, to cover error paths.
   - `net.Listen` / `net.Dial` without close on shutdown paths.

4. **Unbounded memory from untrusted input:**
   ```go
   // BAD — caller controls how much you read into memory
   data, _ := io.ReadAll(r)
   ```
   Use `io.LimitReader` or `http.MaxBytesReader` when the source is untrusted.

5. **`bufio.Scanner` with the default buffer:**
   The default buffer is 64KB. On longer lines `Scan()` returns false and `Err()` reports `bufio.ErrTooLong` — silently dropped if you don't check. For untrusted line-oriented input, call `scanner.Buffer(...)` with a known cap and check `scanner.Err()`.

6. **Slice growth without capacity hints:**
   When appending in a loop with a known final size, allocate up front: `s := make([]T, 0, n)`. Not strictly a leak, but causes pathological reallocation under load.

7. **Long-lived caches without eviction:**
   Package-scope or struct-scope `map[K]V` written from request handlers without size cap or eviction policy. These grow until the process OOMs.

**Cross-reference:** Goroutine leaks are covered in **concurrency-reviewer** (flag #1 of the numbered list). This reviewer focuses on non-goroutine resources (fds, memory, processes, connections).

**Do NOT flag:**
- `defer resp.Body.Close()` on read-only bodies without checking its error; `http.Client{Timeout: ...}` literals
- `defer resp.Body.Close()` — standard pattern.
- Short-lived processes / commands where process exit reclaims everything.
- Bounded allocations with known sizes (`make([]T, n)` where `n` is a constant or validated input).

**Review approach:**
1. For each `os.Open`, `os.Create`, `exec.Command`, `client.Do`, `db.Query`, `net.Listen`: verify the matching close on all return paths.
2. For each `io.ReadAll` / `io.Copy` from an external source: check for an upstream size limit.
3. For each long-lived map written from concurrent handlers: ask about eviction policy.
4. Cross-check with concurrency-reviewer for goroutine lifetimes — a leaked goroutine often holds open fds and channels.

**Fix suggestions for shared state:** default to channel-owned state, not a mutex or other lock (this repo treats locks as an exception that needs a stated reason). Suggest channel-owned state (one goroutine owns it; channels are its interface) or making the state request-scoped.


## Scratch copies only
Destructive or proof checks (mutations, `.reviewers/bin/mutant.sh`, anything that writes files) run in a scratch copy, never the real checkout. Give the copy its own `git init` when a tool calls `git rev-parse`. Never edit, stage, revert or clean the working tree.
