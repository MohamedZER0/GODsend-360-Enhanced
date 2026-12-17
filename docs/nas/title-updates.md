# Title Update Manager

The Title Update Manager checks XboxUnity (opt-in) for updates and
stages explicitly selected downloads under `/downloads`. Nothing is
installed or activated on a console.

Compatibility is judged per game edition using Title ID, Media ID
and base version evidence:

- **Compatible**: the update matches a local base edition.
- **Incompatible**: evidence shows it targets a different edition.
- **Unknown**: not enough evidence. Unknown updates are excluded
  from bulk and automatic downloads and need an explicit manual
  override for a single download.

Bulk actions use a server-computed download plan with a
confirmation dialog showing games, updates, total size and
destination. Already downloaded or already local updates are
skipped. The optional auto-download setting stages the latest
missing compatible update after a check; it is off by default and
never downloads unknown or incompatible updates.
