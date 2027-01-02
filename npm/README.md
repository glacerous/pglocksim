# pglocksim

Thin Node.js wrapper for [`glacerous/pglocksim`](https://github.com/glacerous/pglocksim). On first run it downloads the matching prebuilt Go binary from GitHub Releases, verifies its SHA256 against `checksums.txt`, caches it under `~/.cache/pglocksim/`, and forwards all arguments.

```bash
npx pglocksim check --schema db/schema.sql db/migrations/
```

Full documentation: https://github.com/glacerous/pglocksim
