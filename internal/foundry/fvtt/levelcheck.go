package fvtt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"

	"github.com/golang/snappy"
	"github.com/syndtr/goleveldb/leveldb/journal"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

// goleveldb trusts the lengths it finds in a database: a manifest field
// length, a table's block handle and a snappy block's decoded size each go
// straight into an allocation. For a database a stranger uploaded that is an
// out-of-memory crash in a few bytes, and an allocation failure is not a
// panic that can be recovered. checkLevelDB therefore walks the same
// structures first and refuses the database unless every length it will act
// on is backed by bytes that are really there.

// levelBlockSlack is what a table block may exceed the largest document by:
// the block's key, restart array and entry headers.
const levelBlockSlack = 1 << 20

// maxLevels bounds the level number in a manifest record; goleveldb sizes a
// slice by it. LevelDB itself uses seven levels.
const maxLevels = 64

var errLevelDB = errors.New("fvtt: leveldb: malformed database")

// The manifest's record tags (leveldb's VersionEdit).
const (
	tagComparer       = 1
	tagJournalNum     = 2
	tagNextFileNum    = 3
	tagSeqNum         = 4
	tagCompactPointer = 5
	tagDeletedTable   = 6
	tagAddedTable     = 7
	tagPrevJournalNum = 9
)

// checkLevelDB validates the live manifest and every table it references.
// spend, when not nil, is told the size of every block the check decodes
// and of every entry it visits (as zero); an error from it ends the check
// and is returned as it is.
func checkLevelDB(stor *memStorage, maxBlock int, spend func(n int) error) error {
	if spend == nil {
		spend = func(int) error { return nil }
	}
	manifest, ok := stor.files[stor.manifest]
	if !ok {
		return errLevelDB
	}
	tables, err := manifestTables(manifest)
	if err != nil {
		return err
	}
	for num, size := range tables {
		data, ok := stor.files[storage.FileDesc{Type: storage.TypeTable, Num: num}]
		if !ok {
			// Dropped by a later record, or missing: goleveldb reports the
			// latter itself, without allocating.
			continue
		}
		// goleveldb finds the footer by the size the manifest records, not
		// by the file's, so the two must agree for the check to cover what
		// will be read.
		if size != int64(len(data)) {
			return errLevelDB
		}
		if err := checkTable(data, maxBlock, spend); err != nil {
			return err
		}
	}
	return nil
}

// manifestTables validates every record of a manifest and returns the size
// of each table it ever adds.
func manifestTables(manifest []byte) (map[int64]int64, error) {
	tables := map[int64]int64{}
	// Strict, with checksums: the same reading goleveldb is opened with, so
	// both see the same records.
	jr := journal.NewReader(bytes.NewReader(manifest), nil, true, true)
	for {
		rr, err := jr.Next()
		if errors.Is(err, io.EOF) {
			return tables, nil
		}
		if err != nil {
			return nil, errLevelDB
		}
		record, err := io.ReadAll(rr)
		if err != nil {
			return nil, errLevelDB
		}
		if err := checkManifestRecord(record, tables); err != nil {
			return nil, err
		}
	}
}

func checkManifestRecord(record []byte, tables map[int64]int64) error {
	c := cursor{data: record}
	for !c.done() {
		switch c.uvarint() {
		case tagComparer:
			c.bytes()
		case tagJournalNum, tagNextFileNum, tagSeqNum, tagPrevJournalNum:
			c.uvarint()
		case tagCompactPointer:
			c.level()
			c.bytes()
		case tagDeletedTable:
			c.level()
			c.uvarint()
		case tagAddedTable:
			c.level()
			num, size := int64(c.uvarint()), int64(c.uvarint())
			c.bytes()
			c.bytes()
			if num < 0 || size < 0 {
				c.failed = true
			}
			tables[num] = size
		default:
			// goleveldb skips an unknown tag without consuming anything, so
			// what follows would be read differently here and there.
			c.failed = true
		}
		if c.failed {
			return errLevelDB
		}
	}
	return nil
}

// cursor reads varint-framed fields, turning any overrun into failed.
type cursor struct {
	data   []byte
	failed bool
}

func (c *cursor) done() bool { return c.failed || len(c.data) == 0 }

func (c *cursor) uvarint() uint64 {
	v, n := binary.Uvarint(c.data)
	if n <= 0 {
		c.failed = true
		return 0
	}
	c.data = c.data[n:]
	return v
}

func (c *cursor) level() {
	if c.uvarint() > maxLevels {
		c.failed = true
	}
}

// bytes consumes a length-prefixed field and returns it.
func (c *cursor) bytes() []byte {
	n := c.uvarint()
	if c.failed || n > uint64(len(c.data)) {
		c.failed = true
		return nil
	}
	field := c.data[:n]
	c.data = c.data[n:]
	return field
}

const (
	tableFooterLen  = 48
	tableMagic      = "\x57\xfb\x80\x8b\x24\x75\x47\xdb"
	blockTrailerLen = 5
	blockRaw        = 0
	blockSnappy     = 1
)

type blockHandle struct{ offset, length uint64 }

func decodeHandle(data []byte) (blockHandle, int) {
	offset, n := binary.Uvarint(data)
	if n <= 0 {
		return blockHandle{}, 0
	}
	length, m := binary.Uvarint(data[n:])
	if m <= 0 {
		return blockHandle{}, 0
	}
	return blockHandle{offset: offset, length: length}, n + m
}

// checkTable validates a table file: the footer, the metaindex and index
// blocks, and the handle of every data block the index points at.
func checkTable(table []byte, maxBlock int, spend func(n int) error) error {
	if len(table) < tableFooterLen {
		return errLevelDB
	}
	footer := table[len(table)-tableFooterLen:]
	if string(footer[tableFooterLen-len(tableMagic):]) != tableMagic {
		return errLevelDB
	}
	meta, n := decodeHandle(footer)
	if n == 0 {
		return errLevelDB
	}
	index, m := decodeHandle(footer[n:])
	if m == 0 {
		return errLevelDB
	}
	block, err := loadBlock(table, meta, maxBlock)
	if err != nil {
		return err
	}
	if err := spend(len(block)); err != nil {
		return err
	}
	if block, err = loadBlock(table, index, maxBlock); err != nil {
		return err
	}
	if err := spend(len(block)); err != nil {
		return err
	}
	return walkBlock(block, func(value []byte) error {
		handle, n := decodeHandle(value)
		if n == 0 {
			return errLevelDB
		}
		if _, err := checkHandle(table, handle, maxBlock); err != nil {
			return err
		}
		return spend(0)
	})
}

// checkHandle verifies that a block lies inside the table and decodes to at
// most maxBlock bytes, and returns its stored bytes without the trailer.
func checkHandle(table []byte, h blockHandle, maxBlock int) ([]byte, error) {
	size := uint64(len(table))
	if h.length > uint64(maxBlock) || h.length+blockTrailerLen > size || h.offset > size-h.length-blockTrailerLen {
		return nil, errLevelDB
	}
	stored := table[h.offset : h.offset+h.length]
	switch table[h.offset+h.length] {
	case blockRaw:
	case blockSnappy:
		n, err := snappy.DecodedLen(stored)
		if err != nil || n > maxBlock {
			return nil, errLevelDB
		}
	default:
		return nil, errLevelDB
	}
	return stored, nil
}

func loadBlock(table []byte, h blockHandle, maxBlock int) ([]byte, error) {
	stored, err := checkHandle(table, h, maxBlock)
	if err != nil {
		return nil, err
	}
	if table[h.offset+h.length] == blockRaw {
		return stored, nil
	}
	block, err := snappy.Decode(nil, stored)
	if err != nil {
		return nil, errLevelDB
	}
	return block, nil
}

// walkBlock visits the value of every entry of a block, and checks that each
// restart point lands on an entry: goleveldb seeks through the restart array,
// and a restart aimed into the middle of an entry would make it read values
// this walk never saw.
//
// The restart points must also come in ascending order, as every writer
// leaves them. That lets them be checked against the entries in step, with
// nothing held: an index block can have millions of entries, and a set of
// their offsets was five times the block.
func walkBlock(block []byte, visit func(value []byte) error) error {
	if len(block) < 4 {
		return errLevelDB
	}
	restarts := int64(binary.LittleEndian.Uint32(block[len(block)-4:]))
	end := int64(len(block)) - 4*(restarts+1)
	if end < 0 {
		return errLevelDB
	}
	restart := func(i int64) int64 { return int64(binary.LittleEndian.Uint32(block[end+4*i:])) }
	next := int64(0) // the first restart point not yet met
	c := cursor{data: block[:end]}
	for !c.done() {
		start := end - int64(len(c.data))
		for next < restarts && restart(next) == start {
			next++
		}
		if next < restarts && restart(next) < start {
			// Behind this entry and not at the start of an earlier one: out
			// of order, or inside the entry before.
			return errLevelDB
		}
		c.uvarint() // shared key bytes
		unshared, valueLen := c.uvarint(), c.uvarint()
		if c.failed || unshared > uint64(len(c.data)) {
			return errLevelDB
		}
		c.data = c.data[unshared:]
		if valueLen > uint64(len(c.data)) {
			return errLevelDB
		}
		if err := visit(c.data[:valueLen]); err != nil {
			return err
		}
		c.data = c.data[valueLen:]
	}
	if c.failed {
		return errLevelDB
	}
	// What is left may only point at the end of the entries, where an empty
	// block's one restart point lies.
	for ; next < restarts; next++ {
		if restart(next) != end {
			return errLevelDB
		}
	}
	return nil
}
