package fvtt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/golang/snappy"
	"github.com/syndtr/goleveldb/leveldb/journal"
	"github.com/syndtr/goleveldb/leveldb/storage"
)

// manifestOf frames records the way LevelDB's manifest does.
func manifestOf(t testing.TB, records ...[]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	jw := journal.NewWriter(&buf)
	for _, rec := range records {
		w, err := jw.Next()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := jw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func uv(vs ...uint64) []byte {
	var out []byte
	for _, v := range vs {
		out = binary.AppendUvarint(out, v)
	}
	return out
}

func lenBytes(s string) []byte {
	return append(uv(uint64(len(s))), s...)
}

const comparer = "leveldb.BytewiseComparator"

func TestManifestCheck(t *testing.T) {
	t.Parallel()
	ikey := "k\x01\x00\x00\x00\x00\x00\x00\x00"
	header := append(append(uv(tagComparer), lenBytes(comparer)...), uv(tagJournalNum, 3, tagNextFileNum, 9, tagSeqNum, 7, tagPrevJournalNum, 0)...)
	addTable := func(level, num, size uint64) []byte {
		rec := uv(tagAddedTable, level, num, size)
		rec = append(rec, lenBytes(ikey)...)
		return append(rec, lenBytes(ikey)...)
	}
	good := [][]byte{header, addTable(0, 5, 1234), append(uv(tagCompactPointer, 1), lenBytes(ikey)...), uv(tagDeletedTable, 0, 4)}
	tables, err := manifestTables(manifestOf(t, good...), noSpend)
	if err != nil || len(tables) != 1 || tables[5].size != 1234 || tables[5].levels != 1 {
		t.Fatalf("good manifest: tables = %v, err = %v", tables, err)
	}

	bad := map[string][]byte{
		// The comparer name claims a terabyte; goleveldb would allocate it.
		"huge field length":   uv(tagComparer, 1<<40),
		"field past the end":  append(uv(tagComparer, 30), "short"...),
		"huge level":          addTable(1<<40, 5, 10),
		"huge level, deleted": uv(tagDeletedTable, 1<<32, 4),
		"huge level, pointer": append(uv(tagCompactPointer, 1<<32), lenBytes(ikey)...),
		"negative table size": addTable(0, 5, 1<<63),
		"negative table num":  addTable(0, 1<<63, 5),
		"huge key length":     append(uv(tagAddedTable, 0, 5, 10), uv(1<<50)...),
		"truncated varint":    {tagJournalNum, 0x80},
		"unknown tag":         uv(8, 1),
	}
	for name, rec := range bad {
		if _, err := manifestTables(manifestOf(t, header, rec), noSpend); !errors.Is(err, errLevelDB) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
	}
	for name, raw := range map[string][]byte{
		"not a journal":   []byte(strings.Repeat("garbage ", 20)),
		"torn last chunk": manifestOf(t, good...)[:20],
	} {
		if _, err := manifestTables(raw, noSpend); !errors.Is(err, errLevelDB) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
	}
	if tables, err := manifestTables(nil, noSpend); err != nil || len(tables) != 0 {
		t.Errorf("empty manifest: %v %v", tables, err)
	}
}

// blockOf builds a table block: entries with full keys, one restart each.
func blockOf(entries ...[2]string) []byte {
	var out []byte
	var restarts []uint32
	for _, e := range entries {
		restarts = append(restarts, uint32(len(out)))
		out = append(out, uv(0, uint64(len(e[0])), uint64(len(e[1])))...)
		out = append(out, e[0]...)
		out = append(out, e[1]...)
	}
	for _, r := range restarts {
		out = binary.LittleEndian.AppendUint32(out, r)
	}
	return binary.LittleEndian.AppendUint32(out, uint32(len(restarts)))
}

// tableOf lays out data, metaindex and index blocks and a footer. Each part
// is (stored bytes, block type). indexValue, when not nil, replaces the
// index's only handle.
func tableOf(data []byte, dataType byte, indexValue []byte, mutateIndex func([]byte) []byte) []byte {
	var out []byte
	put := func(stored []byte, typ byte) blockHandle {
		h := blockHandle{offset: uint64(len(out)), length: uint64(len(stored))}
		out = append(out, stored...)
		out = append(out, typ, 0, 0, 0, 0)
		return h
	}
	dataHandle := put(data, dataType)
	metaHandle := put(blockOf(), blockRaw)
	if indexValue == nil {
		indexValue = uv(dataHandle.offset, dataHandle.length)
	}
	index := blockOf([2]string{"zzz", string(indexValue)})
	if mutateIndex != nil {
		index = mutateIndex(index)
	}
	indexHandle := put(index, blockRaw)
	footer := make([]byte, tableFooterLen)
	n := copy(footer, uv(metaHandle.offset, metaHandle.length))
	copy(footer[n:], uv(indexHandle.offset, indexHandle.length))
	copy(footer[tableFooterLen-len(tableMagic):], tableMagic)
	return append(out, footer...)
}

func noSpend(int) error { return nil }

// checkTable checks one table with nothing charged.
func checkTable(table []byte, maxBlock int) error {
	return (&levelCheck{maxBlock: maxBlock, spend: noSpend, item: noSpend, entries: 1 << 30}).table(table)
}

func TestTableCheck(t *testing.T) {
	t.Parallel()
	const maxBlock = 1 << 16
	data := blockOf([2]string{"key\x01\x00\x00\x00\x00\x00\x00\x00", "value"})
	if err := checkTable(tableOf(data, blockRaw, nil, nil), maxBlock); err != nil {
		t.Fatalf("valid table refused: %v", err)
	}
	if err := checkTable(tableOf(snappy.Encode(nil, data), blockSnappy, nil, nil), maxBlock); err != nil {
		t.Fatalf("valid snappy table refused: %v", err)
	}

	// A snappy block is a varint decoded length followed by the stream:
	// four bytes can claim four gigabytes.
	bomb := append(uv(0xffffffff), 0x00)
	big := snappy.Encode(nil, make([]byte, maxBlock+1))
	badFooter := func(mutate func(footer []byte)) []byte {
		table := tableOf(data, blockRaw, nil, nil)
		mutate(table[len(table)-tableFooterLen:])
		return table
	}
	bad := map[string][]byte{
		"snappy bomb":             tableOf(bomb, blockSnappy, nil, nil),
		"snappy over the cap":     tableOf(big, blockSnappy, nil, nil),
		"snappy garbage header":   tableOf([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, blockSnappy, nil, nil),
		"unknown block type":      tableOf(data, 7, nil, nil),
		"handle past the end":     tableOf(data, blockRaw, uv(0, 1<<40), nil),
		"handle offset overflow":  tableOf(data, blockRaw, uv(^uint64(0)-2, 4), nil),
		"handle over the cap":     tableOf(make([]byte, maxBlock+1), blockRaw, nil, nil),
		"handle not a varint":     tableOf(data, blockRaw, []byte{0x80}, nil),
		"restart inside an entry": tableOf(data, blockRaw, nil, func(b []byte) []byte { binary.LittleEndian.PutUint32(b[len(b)-8:], 2); return b }),
		"restart count too large": tableOf(data, blockRaw, nil, func(b []byte) []byte { binary.LittleEndian.PutUint32(b[len(b)-4:], 1<<30); return b }),
		"entry past the block":    tableOf(data, blockRaw, nil, func(b []byte) []byte { b[2] = 0x7f; return b }),
		"bad magic":               badFooter(func(f []byte) { f[tableFooterLen-1] ^= 0xff }),
		"index handle huge":       badFooter(func(f []byte) { copy(f, bytes.Repeat([]byte{0xff}, 9)); f[9] = 0x01 }),
		"too short":               []byte(tableMagic),
		"empty":                   nil,
	}
	for name, table := range bad {
		if err := checkTable(table, maxBlock); !errors.Is(err, errLevelDB) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
	}
}

func TestCheckLevelDBTiesTableSizeToManifest(t *testing.T) {
	t.Parallel()
	ikey := "k\x01\x00\x00\x00\x00\x00\x00\x00"
	table := tableOf(blockOf([2]string{ikey, "v"}), blockRaw, nil, nil)
	manifest := func(size int) []byte {
		rec := append(uv(tagComparer), lenBytes(comparer)...)
		rec = append(rec, uv(tagAddedTable, 0, 5, uint64(size))...)
		rec = append(rec, lenBytes(ikey)...)
		rec = append(rec, lenBytes(ikey)...)
		return manifestOf(t, rec)
	}
	fd := storage.FileDesc{Type: storage.TypeManifest, Num: 1}
	stor := func(size int) *memStorage {
		return &memStorage{manifest: fd, files: map[storage.FileDesc][]byte{
			fd:                                  manifest(size),
			{Type: storage.TypeTable, Num: 5}:   table,
			{Type: storage.TypeTable, Num: 999}: []byte("an unreferenced table is never opened, so never checked"),
		}}
	}
	if err := checkLevelDB(stor(len(table)), 1<<16, 1<<30, nil, nil); err != nil {
		t.Errorf("matching size refused: %v", err)
	}
	// goleveldb looks for the footer at the manifest's size; a size that is
	// not the file's would aim it at bytes this check never looked at.
	if err := checkLevelDB(stor(len(table)-10), 1<<16, 1<<30, nil, nil); !errors.Is(err, errLevelDB) {
		t.Errorf("size mismatch: err = %v, want a refusal", err)
	}
	if err := checkLevelDB(&memStorage{files: map[storage.FileDesc][]byte{}}, 1<<16, 1<<30, nil, nil); !errors.Is(err, errLevelDB) {
		t.Errorf("no manifest: err = %v, want a refusal", err)
	}
}

// TestHostileLevelDBDirectories runs whole uploads whose database would make
// goleveldb allocate without bound, through Read: each must come back as "no
// documents", promptly.
func TestHostileLevelDBDirectories(t *testing.T) {
	t.Parallel()
	real := levelDB(t, "w/data/journal", true, map[string]any{
		"!journal!j000000000000001": obj{"_id": "j000000000000001", "name": "J", "pages": []any{}},
	})
	clone := func(mutate func(get func(string) *entry)) []entry {
		out := make([]entry, len(real))
		for i, e := range real {
			out[i] = entry{e.name, bytes.Clone(e.data)}
		}
		mutate(func(suffix string) *entry {
			for i := range out {
				if strings.Contains(out[i].name, suffix) {
					return &out[i]
				}
			}
			return nil
		})
		return out
	}
	if w := readZip(t, real...); len(w.Journals) != 1 {
		t.Fatalf("baseline fixture did not read")
	}
	cases := map[string][]entry{
		"manifest with a terabyte field": clone(func(get func(string) *entry) {
			get("MANIFEST-").data = manifestOf(t, uv(tagComparer, 1<<40))
		}),
		"table truncated": clone(func(get func(string) *entry) {
			e := get(".ldb")
			e.data = e.data[:len(e.data)/2]
		}),
		"table footer aimed past the file": clone(func(get func(string) *entry) {
			e := get(".ldb")
			footer := e.data[len(e.data)-tableFooterLen:]
			copy(footer, bytes.Repeat([]byte{0xff}, 9))
			footer[9] = 0x01
		}),
		"table bytes flipped": clone(func(get func(string) *entry) {
			e := get(".ldb")
			for i := range e.data[:len(e.data)-tableFooterLen] {
				e.data[i] ^= 0x5a
			}
		}),
		"current names nothing": clone(func(get func(string) *entry) {
			get("CURRENT").data = []byte("MANIFEST-999999\n")
		}),
		"current is junk": clone(func(get func(string) *entry) {
			get("CURRENT").data = []byte("../../etc/passwd")
		}),
	}
	for name, entries := range cases {
		_, err := Read([]File{{Name: "w.zip", Data: zipOf(t, entries...)}})
		if !errors.Is(err, ErrNoDocuments) {
			t.Errorf("%s: err = %v, want ErrNoDocuments", name, err)
		}
	}
}

// TestWalkBlockRestarts pins what walkBlock makes of a restart array: every
// point on an entry (or on the end of the entries), in ascending order. It
// checks that without remembering the entries, so the order is part of it.
func TestWalkBlockRestarts(t *testing.T) {
	// Not parallel: it counts what the process allocates.
	// Two entries of five bytes: no shared key bytes, a key and a value of
	// one byte each.
	entries := []byte{0, 1, 1, 'a', 'x', 0, 1, 1, 'b', 'y'}
	block := func(restarts ...uint32) []byte {
		b := bytes.Clone(entries)
		for _, r := range restarts {
			b = binary.LittleEndian.AppendUint32(b, r)
		}
		return binary.LittleEndian.AppendUint32(b, uint32(len(restarts)))
	}
	for name, c := range map[string]struct {
		restarts []uint32
		ok       bool
	}{
		"none":                    {nil, true},
		"every entry":             {[]uint32{0, 5}, true},
		"the second only":         {[]uint32{5}, true},
		"repeated":                {[]uint32{0, 0, 5, 5}, true},
		"the end of the entries":  {[]uint32{0, 10}, true},
		"out of order":            {[]uint32{5, 0}, false},
		"inside the first entry":  {[]uint32{0, 3}, false},
		"inside the second entry": {[]uint32{0, 5, 7}, false},
		"past the end":            {[]uint32{0, 11}, false},
		"inside, then the end":    {[]uint32{2, 10}, false},
	} {
		visited := 0
		err := walkBlock(block(c.restarts...), func(int, []byte) error { visited++; return nil })
		if c.ok && (err != nil || visited != 2) {
			t.Errorf("%s: err = %v after %d entries, want both visited", name, err, visited)
		}
		if !c.ok && !errors.Is(err, errLevelDB) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
	}
	// An index of a million entries is walked without a set of them.
	var big []byte
	for range 1 << 20 {
		big = append(big, 0, 1, 1, 'a', 'x')
	}
	big = binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(big, 0), 1)
	got := allocated(func() {
		if err := walkBlock(big, func(int, []byte) error { return nil }); err != nil {
			t.Errorf("large block: %v", err)
		}
	})
	if got > 1<<20 {
		t.Errorf("walking a block of a million entries allocated %d bytes", got)
	}
}

// TestTableDataBlocksFollowOneAnother: an index may not point at the same
// bytes twice. To goleveldb every handle is a block to read and decode, so
// an index of a million handles to one block was a million blocks for the
// price of one.
func TestTableDataBlocksFollowOneAnother(t *testing.T) {
	t.Parallel()
	const maxBlock = 1 << 16
	ikey := func(k string) string { return k + "\x01\x00\x00\x00\x00\x00\x00\x00" }
	data := blockOf([2]string{ikey("a"), "value"})
	whole := string(uv(0, uint64(len(data))))
	index := func(handles ...string) func([]byte) []byte {
		return func([]byte) []byte {
			var entries [][2]string
			for i, h := range handles {
				entries = append(entries, [2]string{ikey(string(rune('a' + i))), h})
			}
			return blockOf(entries...)
		}
	}
	if err := checkTable(tableOf(data, blockRaw, nil, index(whole)), maxBlock); err != nil {
		t.Fatalf("one handle to the block refused: %v", err)
	}
	for name, table := range map[string][]byte{
		"the same block twice":   tableOf(data, blockRaw, nil, index(whole, whole)),
		"a block inside another": tableOf(data, blockRaw, nil, index(whole, string(uv(1, uint64(len(data)-1))))),
		"a block before another": tableOf(append(append([]byte{}, data...), data...), blockRaw, nil, index(string(uv(uint64(len(data)), uint64(len(data)))), whole)),
	} {
		if err := checkTable(table, maxBlock); !errors.Is(err, errLevelDB) {
			t.Errorf("%s: err = %v, want a refusal", name, err)
		}
	}
}

// TestCheckVisitsEveryItem: the check reports every block and every entry
// goleveldb will touch, in tables and in logs, with its size, and a table
// once for each level it is listed in.
func TestCheckVisitsEveryItem(t *testing.T) {
	t.Parallel()
	ikey := func(k string) string { return k + "\x01\x00\x00\x00\x00\x00\x00\x00" }
	data := blockOf([2]string{ikey("a"), "value"}, [2]string{ikey("b"), ""}, [2]string{ikey("c"), "a longer value"})
	for name, typ := range map[string]byte{"raw": blockRaw, "snappy": blockSnappy} {
		stored := data
		if typ == blockSnappy {
			stored = snappy.Encode(nil, data)
		}
		table := tableOf(stored, typ, nil, nil)
		var items []int
		c := &levelCheck{entries: 1 << 30, maxBlock: 1 << 16, spend: noSpend, item: func(size int) error { items = append(items, size); return nil }}
		if err := c.table(table); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		// The block by its stored bytes and trailer, then its entries by
		// key and value.
		if want := []int{len(stored) + blockTrailerLen, 9 + 5, 9, 9 + 14}; !reflect.DeepEqual(items, want) {
			t.Errorf("%s table: items = %v, want %v", name, items, want)
		}
	}

	table := tableOf(data, blockRaw, nil, nil)
	added := func(level uint64) []byte {
		rec := uv(tagAddedTable, level, 5, uint64(len(table)))
		rec = append(rec, lenBytes(ikey("a"))...)
		return append(rec, lenBytes(ikey("c"))...)
	}
	batch := func(entries ...[]byte) []byte {
		rec := make([]byte, batchHeaderLen)
		for _, e := range entries {
			rec = append(rec, e...)
		}
		return rec
	}
	put := func(k, v string) []byte { return append(append([]byte{batchPut}, lenBytes(k)...), lenBytes(v)...) }
	del := func(k string) []byte { return append([]byte{0}, lenBytes(k)...) }
	fd := storage.FileDesc{Type: storage.TypeManifest, Num: 1}
	count := func(levels []uint64, logs ...[]byte) (items int) {
		t.Helper()
		records := [][]byte{append(uv(tagComparer), lenBytes(comparer)...)}
		for _, level := range levels {
			records = append(records, added(level))
		}
		stor := &memStorage{manifest: fd, files: map[storage.FileDesc][]byte{
			fd:                                manifestOf(t, records...),
			{Type: storage.TypeTable, Num: 5}: table,
		}}
		for i, log := range logs {
			stor.files[storage.FileDesc{Type: storage.TypeJournal, Num: int64(10 + i)}] = log
		}
		if err := checkLevelDB(stor, 1<<16, 1<<30, nil, func(int) error { items++; return nil }); err != nil {
			t.Fatal(err)
		}
		return
	}
	// The manifest's two records, the table's block and its three entries.
	if items := count([]uint64{0}); items != 2+1+3 {
		t.Errorf("one level: %d items, want 6", items)
	}
	// Listed again in the level it is in already adds a record, no more.
	if items := count([]uint64{0, 0}); items != 3+1+3 {
		t.Errorf("one level, twice: %d items, want 7", items)
	}
	if items := count([]uint64{0, 3, 7}); items != 4+3*(1+3) {
		t.Errorf("three levels: %d items, want 16", items)
	}
	// Two logs of two batches each. The last batch is cut off inside its
	// second entry: goleveldb takes the first before it gives up.
	torn := batch(put("k4", "v"), put("k5", "value"))
	logs := [][]byte{
		manifestOf(t, batch(put("k1", "value"), del("k1"), put("", "")), batch()),
		manifestOf(t, batch(put("k3", "0123456789")), torn[:len(torn)-3], []byte("short")),
	}
	if items := count([]uint64{0}, logs...); items != 6+5+5 {
		t.Errorf("with the logs: %d items, want 6 and five entries in five records", items)
	}
	// Each entry by its key and value, then its batch by the header and
	// what was read of the entries.
	for i, want := range [][]int{{7, 2, 0, batchHeaderLen + 9, batchHeaderLen}, {12, batchHeaderLen + 12, 3, batchHeaderLen + 3, 5}} {
		var sizes []int
		c := &levelCheck{entries: 1 << 30, item: func(size int) error { sizes = append(sizes, size); return nil }}
		if err := c.log(logs[i]); err != nil || !reflect.DeepEqual(sizes, want) {
			t.Errorf("log %d: items = %v, err = %v, want %v", i, sizes, err, want)
		}
	}
}

// TestManifestTableSizes: one table number has one size. goleveldb reads a
// table by the size of the record that lists it, and the check compares one
// size with the file.
func TestManifestTableSizes(t *testing.T) {
	t.Parallel()
	ikey := "k\x01\x00\x00\x00\x00\x00\x00\x00"
	addTable := func(level, num, size uint64) []byte {
		rec := uv(tagAddedTable, level, num, size)
		rec = append(rec, lenBytes(ikey)...)
		return append(rec, lenBytes(ikey)...)
	}
	tables, err := manifestTables(manifestOf(t, addTable(0, 5, 100), addTable(1, 5, 100), addTable(1, 5, 100), addTable(2, 6, 7)), noSpend)
	if err != nil || len(tables) != 2 || tables[5].levels != 2 || tables[6].levels != 1 {
		t.Errorf("tables = %+v, err = %v, want table 5 in two levels and table 6 in one", tables, err)
	}
	if _, err := manifestTables(manifestOf(t, addTable(0, 5, 100), addTable(1, 5, 101)), noSpend); !errors.Is(err, errLevelDB) {
		t.Errorf("one table with two sizes: err = %v, want a refusal", err)
	}
}
