# Security and Threat Model

## Defended Threats
- **Sudden power cut / crash mid-write**: see the durability table in the README; an incomplete last log record is discarded.
- **Failed or partial writes**: the database stops accepting writes until reopened.
- **Corrupted disk blocks**: log records, data blocks, table footers and log headers are checksummed.
- **Concurrent directory access**: an operating system lock on `LOCK` refuses a second opener (see ADR-0003 for platforms without one).

## Non-defended Threats
- **Byzantine corruption**: hardware bitflips occurring in RAM are not detected.
- **Damaged SSTable index or Bloom filter**: they carry no checksum.
- **Filesystems that ignore fsync or locks**, such as some network mounts.
