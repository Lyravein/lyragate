# Encrypted JSON store

`store` owns one opaque JSON document. It uses only Go's standard library and serializes goroutines internally. On Linux, before the first persistence or migration it acquires an exclusive nonblocking `syscall.Flock` on a stable mode-`0600` `<path>.lock` sidecar. Read-only `Open` never creates that file. Competing writers permanently lock the contending instance; `Close` releases ownership without removing the stable sidecar. After obtaining ownership it rechecks the original encrypted bytes against the startup SHA-256 fingerprint and original existence, refusing stale snapshots rather than overwriting newer state. These are advisory cooperative locks; arbitrary writers bypassing the protocol and same-user compromise remain outside the protection. It does not load keys from the environment or contact any service; assembly supplies exactly 32 key bytes.

## API

- `FormatVersion uint32 = 1`; sentinel errors: `ErrLocked`, `ErrKey`, `ErrCorrupt`, `ErrNewerVersion`. Use `errors.Is`.
- `Open(path, key, options...)` never writes. A missing file yields a usable empty instance; startup failures return both a nonnil permanently locked instance and a sanitized error. Existing files must be regular, mode `0600`, in a real directory of mode `0700`; symlink directory ancestors are rejected. Unsafe permissions are not silently repaired.
- `Load()` returns an independent `json.RawMessage`, or `nil` for a new store. Old registered formats remain untransformed until explicit migration. Callers deliberately receiving JSON own its confidentiality.
- `Save(value)` validates one complete JSON value. A `json.RawMessage` is preserved byte-for-byte, including unknown fields and whitespace. Other values are encoded with `encoding/json`. The store does not invent or validate account/business schemas; a consumer must validate a restored snapshot before using or saving it.
- `Locked()` reports permanent refusal of all data access. There is no unlock method or automatic recovery.
- `Close()` permanently locks, best-effort clears owned key/plaintext bytes, and never persists. All copies of `Store` share synchronized state.

JSON restored into a typed consumer snapshot can lose unknown top-level fields when re-encoded. Assembly must preserve unknown fields if it does not own the full document schema. `Load` itself does not log or format the result; it intentionally returns plaintext. Store formatting, including nested `%#v`, is always redacted; errors never embed paths, JSON, keys, callback errors or filesystem errors.

## Envelope and commits

The binary envelope contains magic `AEGISENC`, a big-endian envelope version, a big-endian JSON format version, a domain-separated SHA-256 key fingerprint, a cryptographically random 96-bit nonce, and AES-256-GCM ciphertext/tag. All bytes preceding the nonce are AAD, so the format version and fingerprint are authenticated. Fingerprint mismatch and any GCM authentication failure are `ErrKey`; authenticated invalid JSON and structural/read failures are `ErrCorrupt`. Newer envelope or authenticated JSON format versions are rejected.

A save creates a mode-`0600` temporary file in the destination directory, writes all encrypted bytes, syncs and closes it, renames it over the target, and syncs/closes the directory. New state directories are mode `0700`; their parent entries are synchronized. Existing permissive state directories are refused, not chmodded. Pre-rename failures preserve disk and memory and remove the temporary file. A failure after rename leaves a complete new file but uncertain crash durability: the instance is permanently locked and future saves refuse. Temporary-file removal is best effort if the filesystem itself rejects removal.

## Explicit migration

There is no built-in historical schema, identity migration, or v2 converter. `WithMigration(from, fn)` only registers the conversion from `from` to `from+1`; the supported version cannot be overridden. Unknown old formats lock startup closed. An old format is usable only if all required conversions are registered.

To keep startup strictly read-only, migration is a separate explicit `Migrate()` call, not a side effect of `Open` or `Save`. Until it succeeds, `Load` returns the original old-format JSON and `Save` refuses. `Migrate` first durably saves the original encrypted bytes to `<path>.v<oldVersion>.<random128bit>.bak`, then invokes callbacks under the store mutex; callbacks must not call store methods. Callback errors, panic, invalid JSON, and pre-rename write failures leave the original file and in-memory value intact. A post-rename durability failure locks the instance, with the original encrypted bytes retained in the backup. Repeated failed attempts can create multiple unique encrypted backups. No migration runs for a new/current store.

## Validation

Run without network/toolchain fetching:

```bash
GOPROXY=off GOTOOLCHAIN=local CGO_ENABLED=0 go test ./internal/store
GOPROXY=off GOTOOLCHAIN=local CGO_ENABLED=0 go vet ./internal/store
GOPROXY=off GOTOOLCHAIN=local CGO_ENABLED=0 go test -json ./internal/store
```

Tests use project-local disposable directories rather than `/tmp`. Per-instance private filesystem hooks inject mid-write, file-sync/close, directory-sync/close and rename failures. Concurrent save/load/close/format tests are suitable for race instrumentation, but Go's `-race` requires CGO and therefore cannot run with `CGO_ENABLED=0`. Key wiping cannot erase runtime/compiler copies, caller copies, or AES key schedules with a language-level guarantee. Encryption protects offline files/backups, not an attacker controlling the same user account.
