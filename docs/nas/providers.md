# Artwork and metadata providers

All providers are opt-in and disabled by default. Enable them in
Settings, test the connection, then run a batch artwork job or
refresh individual titles. Manual artwork is never overwritten.

- **XboxUnity**: metadata and covers by Title ID. Requests are slow
  (around 11 seconds each); batch jobs are rate limited and cached.
- **RomM**: metadata and covers from your own RomM instance,
  restricted to its Xbox 360 platform. Credentials are sent only to
  your RomM host. External cover URLs reported by RomM are fetched
  only if the separate external-artwork option is enabled, and
  never with RomM credentials. WebP covers are decoded natively.
- **Xbox CDN (legacy)**: the frozen legacy catalog. Box art is
  served over plain HTTP by the exact `download.xbox.com` host, so
  fetching covers requires the separate "Allow legacy HTTP artwork"
  setting (default off). No credentials are ever sent over that
  connection.
- **Internet Archive**: separate operator allowlists for Title
  Update items and original ISO items. Only explicitly allowlisted
  items are considered; restricted or private files are skipped.
  Ownership of a GOD copy does not grant permission to download
  another copy. Respect source permissions and access restrictions.
- **Compressatorium**: optional external converter; see
  [conversion-workshop.md](conversion-workshop.md).
