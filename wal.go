package lsmkvengine

import (
	"encoding/binary"
	"hash/crc32"
	"io"
)

// WAL Record types
const (
	recordPut    byte = 1
	recordDelete byte = 2
	recordBatch  byte = 3
)

// Every write (Put, Delete or a whole Batch) is appended as one batch record (ADR-0003):
//
//	[4 bytes CRC32C of everything after it] [2 bytes zero] [4 bytes payload_len] [1 byte type=3]
//	[4 bytes CRC32C of bytes 4..11] [payload]
//	payload: one or more of [1 byte op_type] [2 bytes key_len] [4 bytes val_len] [key] [value]
//
// Logs written by earlier versions hold one record per operation, which is still read:
//
//	[4 bytes CRC32C] [2 bytes key_len] [4 bytes val_len] [1 byte record_type] [key] [value]
const (
	walHeaderLen   = 4 + 2 + 4 + 1
	batchHeaderLen = walHeaderLen + 4
	opHeaderLen    = 1 + 2 + 4
)

var crc32Table = crc32.MakeTable(crc32.Castagnoli)

// WALWriter writes log records to an underlying file.
type WALWriter struct {
	w File
}

// NewWALWriter creates a WALWriter.
func NewWALWriter(w File) *WALWriter {
	return &WALWriter{w: w}
}

// Append writes a Put or Delete record.
func (w *WALWriter) Append(recType byte, key, val []byte) error {
	return w.AppendBatch([]BatchOperation{{Type: recType, Key: key, Value: val}})
}

// AppendBatch writes the operations as a single record: recovery replays all of them or none.
// An error from the underlying file may leave a partial record at the end of the log, so nothing
// else must be appended after it.
func (w *WALWriter) AppendBatch(ops []BatchOperation) error {
	record, err := encodeBatch(ops)
	if err != nil || record == nil {
		return err
	}
	return w.write(record)
}

func (w *WALWriter) write(record []byte) error {
	n, err := w.w.Write(record)
	if err == nil && n != len(record) {
		err = io.ErrShortWrite
	}
	return err
}

// encodeBatch validates ops and builds their record; it returns nil for an empty batch.
func encodeBatch(ops []BatchOperation) ([]byte, error) {
	if len(ops) == 0 {
		return nil, nil
	}
	size := 0
	for _, op := range ops {
		if op.Type != recordPut && op.Type != recordDelete {
			return nil, newLSMError("corrupt_wal", "invalid record type in batch", nil)
		}
		if len(op.Key) > MaxKeyBytes {
			return nil, ErrKeyTooLarge
		}
		if len(op.Value) > MaxValueBytes {
			return nil, ErrValTooLarge
		}
		size += opHeaderLen + len(op.Key) + len(op.Value)
		if size > MaxBatchBytes {
			return nil, ErrBatchTooLarge
		}
	}

	record := make([]byte, batchHeaderLen, batchHeaderLen+size)
	for _, op := range ops {
		record = append(record, op.Type)
		record = binary.LittleEndian.AppendUint16(record, uint16(len(op.Key)&0xffff))
		record = binary.LittleEndian.AppendUint32(record, uint32(len(op.Value)&0x7fffffff))
		record = append(record, op.Key...)
		record = append(record, op.Value...)
	}
	binary.LittleEndian.PutUint32(record[6:10], uint32(size&0x7fffffff))
	record[10] = recordBatch
	binary.LittleEndian.PutUint32(record[11:15], crc32.Checksum(record[4:11], crc32Table))
	binary.LittleEndian.PutUint32(record[0:4], crc32.Checksum(record[4:], crc32Table))
	return record, nil
}

// Sync flushes underlying writes to disk.
func (w *WALWriter) Sync() error {
	return w.w.Sync()
}

// Close closes the underlying file.
func (w *WALWriter) Close() error {
	return w.w.Close()
}

// WALEntry represents a recovered record from a WAL file.
type WALEntry struct {
	Type  byte
	Key   []byte
	Value []byte
}

// ReadWALEntries reads all valid WAL entries from r, one per operation.
// An incomplete record at EOF, or a tail made only of zeros, is tolerated: it is what an
// interrupted append leaves behind. Any other damage returns a corrupt_wal error.
func ReadWALEntries(r io.Reader) ([]WALEntry, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, newLSMError("corrupt_wal", "error reading WAL", err)
	}
	entries, _, err := parseWAL(data)
	return entries, err
}

// parseWAL decodes data and also returns the length of its valid prefix.
func parseWAL(data []byte) ([]WALEntry, int, error) {
	var entries []WALEntry
	off := 0
	for len(data)-off >= walHeaderLen {
		rest := data[off:]
		crcExpected := binary.LittleEndian.Uint32(rest[0:4])
		keyLen := int(binary.LittleEndian.Uint16(rest[4:6]))
		bodyLen := int64(binary.LittleEndian.Uint32(rest[6:10]))
		recType := rest[10]

		header, limit := walHeaderLen, int64(MaxValueBytes)
		switch recType {
		case recordPut, recordDelete:
			if bodyLen > limit {
				return nil, 0, newLSMError("corrupt_wal", "value length exceeds limit", nil)
			}
			bodyLen += int64(keyLen)
		case recordBatch:
			header, limit = batchHeaderLen, MaxBatchBytes
			if len(rest) < header {
				return entries, off, nil
			}
			if crc32.Checksum(rest[4:11], crc32Table) != binary.LittleEndian.Uint32(rest[11:15]) {
				return nil, 0, newLSMError("corrupt_wal", "wal header checksum mismatch", nil)
			}
			if keyLen != 0 || bodyLen == 0 || bodyLen > limit {
				return nil, 0, newLSMError("corrupt_wal", "invalid batch record length", nil)
			}
		default:
			if allZero(rest) {
				return entries, off, nil
			}
			return nil, 0, newLSMError("corrupt_wal", "invalid record type in WAL", nil)
		}

		if bodyLen > int64(len(rest)-header) {
			return entries, off, nil // truncated tail record
		}
		record := rest[:header+int(bodyLen)]
		if crc32.Checksum(record[4:], crc32Table) != crcExpected {
			return nil, 0, newLSMError("corrupt_wal", "wal crc32 checksum mismatch", nil)
		}

		body := record[header:]
		if recType == recordBatch {
			ops, err := decodeOps(body)
			if err != nil {
				return nil, 0, err
			}
			entries = append(entries, ops...)
		} else {
			entries = append(entries, newWALEntry(recType, body[:keyLen], body[keyLen:]))
		}
		off += len(record)
	}
	// What is left is shorter than a header: an interrupted append.
	return entries, off, nil
}

func decodeOps(body []byte) ([]WALEntry, error) {
	var ops []WALEntry
	for len(body) > 0 {
		if len(body) < opHeaderLen {
			return nil, newLSMError("corrupt_wal", "truncated operation in batch record", nil)
		}
		opType := body[0]
		kLen := int64(binary.LittleEndian.Uint16(body[1:3]))
		vLen := int64(binary.LittleEndian.Uint32(body[3:7]))
		body = body[opHeaderLen:]
		if (opType != recordPut && opType != recordDelete) || kLen+vLen > int64(len(body)) {
			return nil, newLSMError("corrupt_wal", "malformed operation in batch record", nil)
		}
		ops = append(ops, newWALEntry(opType, body[:kLen], body[kLen:kLen+vLen]))
		body = body[kLen+vLen:]
	}
	return ops, nil
}

func newWALEntry(recType byte, key, val []byte) WALEntry {
	return WALEntry{
		Type:  recType,
		Key:   append(make([]byte, 0, len(key)), key...),
		Value: append(make([]byte, 0, len(val)), val...),
	}
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}
