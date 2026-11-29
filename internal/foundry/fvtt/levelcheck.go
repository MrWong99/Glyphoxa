package fvtt

import (
	"bufio"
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

// levelCheck is one walk over a database before goleveldb opens it. Its
// callbacks are how the walk is charged; an error from either ends it and is
// returned as it is.
type levelCheck struct {
	// maxBlock caps the decoded size of a table block.
	maxBlock int
	// spend is told the size of every index and metaindex block decoded.
	spend func(n int) error
	// item is told the size of every item goleveldb will visit: a record of
	// the manifest or of a log and a data block, by their bytes, and an
	// entry of a data block, of a metaindex block or of a log, by its key
	// and value.
	item func(size int) error
	// block is where data blocks are decoded, one after another.
	block []byte
	// entries counts down the entries the database may still hold: those of
	// its logs and, version by version and tombstones included, those of its
	// tables' data blocks. See limits.databaseEntries.
	entries int
}

// entry counts one entry of a log or of a data block.
func (c *levelCheck) entry(size int) error {
	if c.entries--; c.entries < 0 {
		return ErrTooLarge
	}
	return c.item(size)
}

// checkLevelDB validates the live manifest and every table it references,
// and visits every entry goleveldb will: those of the tables' data blocks
// and those of the write-ahead logs.
//
// The visit is what lets the entries be charged before any of them costs
// anything. goleveldb replays the logs when the database is opened and
// iterates every version of every key, shadowed and deleted ones too, and
// none of that work shows in the keys it then hands out.
//
// More than maxEntries of them is ErrTooLarge: what an entry costs goleveldb
// (a slot in the memtable that the log is replayed into, a step inside one
// call of an iterator that skips hidden versions) is spent where this
// package cannot look at its context or pace the collector, so their number
// is bounded before the database is opened.
func checkLevelDB(stor *memStorage, maxBlock, maxEntries int, spend, item func(n int) error) error {
	c := &levelCheck{maxBlock: maxBlock, spend: spend, item: item, entries: maxEntries}
	if c.spend == nil {
		c.spend = func(int) error { return nil }
	}
	if c.item == nil {
		c.item = func(int) error { return nil }
	}
	manifest, ok := stor.files[stor.manifest]
	if !ok {
		return errLevelDB
	}
	tables, err := manifestTables(manifest, c.item)
	if err != nil {
		return err
	}
	for num, t := range tables {
		data, ok := stor.files[storage.FileDesc{Type: storage.TypeTable, Num: num}]
		if !ok {
			// Dropped by a later record, or missing: goleveldb reports the
			// latter itself, without allocating.
			continue
		}
		// goleveldb finds the footer by the size the manifest records, not
		// by the file's, so the two must agree for the check to cover what
		// will be read.
		if t.size != int64(len(data)) {
			return errLevelDB
		}
		// A table listed in several levels is iterated once for each. No
		// writer leaves one in more than two (a table moved down a level
		// within one session), so walking it again is the plain way to
		// charge that.
		for range t.levels {
			if err := c.table(data); err != nil {
				return err
			}
		}
	}
	for fd, data := range stor.files {
		if fd.Type != storage.TypeJournal {
			continue
		}
		if err := c.log(data); err != nil {
			return err
		}
	}
	return nil
}

// log visits the entries of the batches in a write-ahead log, read the way
// goleveldb replays it: checksums on, a damaged chunk skipped. What cannot
// be parsed ends its batch; goleveldb stops there too, after it has taken in
// the entries before.
func (c *levelCheck) log(data []byte) error {
	jr := journal.NewReader(bytes.NewReader(data), nil, false, true)
	var br *bufio.Reader
	for {
		rr, err := jr.Next()
		if err != nil {
			return nil
		}
		if br == nil {
			br = bufio.NewReaderSize(rr, 4<<10)
		} else {
			br.Reset(rr)
		}
		// A batch opens with a sequence number and a count; the count is
		// not trusted.
		batch, _ := br.Discard(batchHeaderLen)
		for whole := batch == batchHeaderLen; whole; {
			kind, err := br.ReadByte()
			if err != nil || kind > batchPut {
				break
			}
			size, ok := discardField(br, len(data))
			if ok && kind == batchPut {
				var n int
				n, ok = discardField(br, len(data))
				size += n
			}
			if !ok {
				break
			}
			if err := c.entry(size); err != nil {
				return err
			}
			batch += size
		}
		// The record is an item itself, whatever it held: goleveldb reads
		// and decodes each one.
		if err := c.item(batch); err != nil {
			return err
		}
	}
}

// The layout of a batch in a log (leveldb's WriteBatch).
const (
	batchHeaderLen = 12
	batchPut       = 1
)

// discardField skips a length-prefixed field of at most limit bytes and
// returns its length.
func discardField(br *bufio.Reader, limit int) (int, bool) {
	n, err := binary.ReadUvarint(br)
	if err != nil || n > uint64(limit) {
		return 0, false
	}
	skipped, err := br.Discard(int(n))
	return skipped, err == nil
}

// levelTable is what a manifest says of one table: its size, and how many
// levels it was ever added to.
type levelTable struct {
	size   int64
	levels int
	in     map[uint64]struct{}
}

// manifestTables validates every record of a manifest and returns each
// table it ever adds. item is told the size of every record.
func manifestTables(manifest []byte, item func(size int) error) (map[int64]*levelTable, error) {
	tables := map[int64]*levelTable{}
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
		if err := item(len(record)); err != nil {
			return nil, err
		}
	}
}

func checkManifestRecord(record []byte, tables map[int64]*levelTable) error {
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
			level := c.level()
			num, size := int64(c.uvarint()), int64(c.uvarint())
			c.bytes()
			c.bytes()
			if num < 0 || size < 0 {
				c.failed = true
			}
			t := tables[num]
			if t == nil {
				t = &levelTable{size: size, in: map[uint64]struct{}{}}
				tables[num] = t
			}
			// goleveldb reads a table by the size its record states, each
			// time it is listed. File numbers are never reused, so one
			// number with two sizes is no database a writer left, and only
			// one of the sizes could be the file's.
			if t.size != size {
				c.failed = true
			}
			if _, listed := t.in[level]; !listed {
				t.in[level] = struct{}{}
				t.levels++
			}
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

func (c *cursor) level() uint64 {
	level := c.uvarint()
	if level > maxLevels {
		c.failed = true
	}
	return level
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

// table validates a table file: the footer, the metaindex and index blocks,
// and every data block the index points at, whose entries it visits.
func (c *levelCheck) table(table []byte) error {
	maxBlock, spend := c.maxBlock, c.spend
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
	// goleveldb goes through the metaindex, entry by entry, each time it
	// opens the table. A writer leaves one entry there, or none.
	if err := walkBlock(block, func(key int, value []byte) error {
		return c.item(key + len(value))
	}); err != nil {
		return err
	}
	if block, err = loadBlock(table, index, maxBlock); err != nil {
		return err
	}
	if err := spend(len(block)); err != nil {
		return err
	}
	// The data blocks must follow one another in the file, as every writer
	// lays them out. Then no byte of the table is decoded twice, however
	// many handles the index holds: without the rule an index of a million
	// handles to one block is a million blocks to goleveldb.
	var end uint64
	return walkBlock(block, func(_ int, value []byte) error {
		handle, n := decodeHandle(value)
		if n == 0 || handle.offset < end {
			return errLevelDB
		}
		stored, err := checkHandle(table, handle, maxBlock)
		if err != nil {
			return err
		}
		end = handle.offset + handle.length + blockTrailerLen
		if err := c.item(len(stored) + blockTrailerLen); err != nil {
			return err
		}
		data := stored
		if table[handle.offset+handle.length] == blockSnappy {
			// Into the one buffer: a table is thousands of blocks.
			if data, err = snappy.Decode(c.block[:cap(c.block)], stored); err != nil {
				return errLevelDB
			}
			if cap(data) > cap(c.block) {
				c.block = data
			}
		}
		return walkBlock(data, func(key int, value []byte) error {
			return c.entry(key + len(value))
		})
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

// walkBlock visits every entry of a block, with the length of the part of
// its key that it does not share with the entry before and with its value,
// and checks that each
// restart point lands on an entry: goleveldb seeks through the restart array,
// and a restart aimed into the middle of an entry would make it read values
// this walk never saw.
//
// The restart points must also come in ascending order, as every writer
// leaves them. That lets them be checked against the entries in step, with
// nothing held: an index block can have millions of entries, and a set of
// their offsets was five times the block.
func walkBlock(block []byte, visit func(key int, value []byte) error) error {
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
		if err := visit(int(unshared), c.data[:valueLen]); err != nil {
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
