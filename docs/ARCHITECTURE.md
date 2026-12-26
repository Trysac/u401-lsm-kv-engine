# Architecture

## Components
- **MemTable**: Skiplist implementation supporting concurrent reads and single-writer mutations with tombstones for deletions.
- **WAL**: Append-only log file with CRC32C checksum headers, one record per write (a batch is one record); recovery drops an incomplete last record.
- **SSTable**: Immutable data files structured with checksummed data blocks, an index block and an embedded Bloom filter, both checksummed.
- **Manifest**: Tracks active SSTable generations and level distributions; checksummed and changed atomically by rename and directory sync.
- **Compaction**: Leveled merge sort combining L0 tables into L1 while shedding shadowed keys.
