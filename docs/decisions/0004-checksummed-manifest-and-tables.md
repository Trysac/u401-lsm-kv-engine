# Checksummed manifest and tables, and tables set aside on upgrade

Status: accepted (pending independent review)

## Context

One damaged bit in `MANIFEST` (`"levels"` into `"mevels"`) dropped most keys and made `Open` delete every table, and an empty `MANIFEST` opened as a new database. A damaged Bloom filter or index gave false "not found" answers. An earlier version that died between its two manifest changes during a compaction left the new table unreferenced but whole.

## Decision

- **Manifest.** The first line is `LSMMANIFEST2 <crc32c>`, over the JSON that follows. The JSON must be exactly what the engine encodes, with levels 0 and 1 and distinct IDs below `next_file_id`. A manifest without that line is the earlier format: same validation, no checksum; it is replaced at its next change. An empty or missing manifest beside data is corruption. Nothing is removed before the manifest, the tables it names and the log have been read.
- **Tables.** A 56 byte footer with magic `0x4C534D32` adds CRC32C of the index and of the Bloom filter. The 48 byte footer is still read.
- **Missing log.** `wal_created` in the manifest records that `CURRENT.wal` was durably created. Its length cannot be recorded without a manifest write per record, so truncation is not detected.
- **Unreferenced tables.** Under a manifest of the current format they are removed: the engine names a table before dropping anything it replaces, so they are redundant, and removing them keeps them from piling up. Under an earlier manifest, and for any ID never handed out, they are renamed to `*.sst.orphan` and the rename is synced before the manifest can change. That happens to what earlier versions left, once, so it does not grow in normal use. Deleting them after a grace period was rejected: it would again destroy data without anyone asking.

## Consequences

- No downgrade: earlier code cannot read the new manifest or tables.
- `*.sst.orphan` files use disk until an operator deletes them. They may hold values deleted or overwritten since; they are never read back.
- A new database writes its manifest twice at creation.
