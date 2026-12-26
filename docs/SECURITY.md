# Security and Threat Model

## Defended Threats
- **Sudden power cut / crash mid-write**: see the durability table in the README; an incomplete last log record is discarded.
- **Failed or partial writes**: the database stops accepting writes until reopened.
- **Corrupted disk blocks**: the manifest, log records and their headers, and table footers, data blocks, indexes and Bloom filters are checksummed (files of earlier formats only in part, see ADR-0004).
- **Concurrent directory access**: an operating system lock on `LOCK` refuses a second opener (see ADR-0003 for platforms without one).

## Non-defended Threats
- **Byzantine corruption**: hardware bitflips occurring in RAM are not detected.
- **A truncated log, or one with a zeroed tail**: the writes past that point are lost without an error.
- **A removed `LOCK` file**: a second process can then open the directory.
- **Filesystems that ignore fsync or locks**, such as some network mounts.
