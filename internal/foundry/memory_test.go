package foundry_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// The memory contract of a Foundry import: the web process may hold the
// upload, the unpacked world and the bundle all at once, and the sum must stay
// under memoryContract — the room the import has in a pod that also serves
// everything else. The caps that make it so are spread over three packages
// (the 64 MiB request, fvtt's expansion and decode budgets, the converter's
// image budget and source limit); these tests measure what they add up to.
const memoryContract = 384 << 20

// heapPeak runs fn and returns the highest HeapInuse seen meanwhile, sampled
// from another goroutine. It is an absolute figure: whatever the caller holds
// (the upload) is in it.
func heapPeak(fn func()) uint64 {
	runtime.GC()
	var (
		peak uint64
		stop atomic.Bool
		done = make(chan struct{})
	)
	go func() {
		defer close(done)
		var m runtime.MemStats
		for !stop.Load() {
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapInuse)
			time.Sleep(250 * time.Microsecond)
		}
	}()
	fn()
	stop.Store(true)
	<-done
	// Once more here: a call over in less than a sampling interval may not
	// have been sampled at all.
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return max(peak, m.HeapInuse)
}

// noise is n incompressible bytes, the same every run.
func noise(seed uint64, n int) []byte {
	r := rand.NewChaCha8([32]byte{byte(seed), byte(seed >> 8), 1})
	out := make([]byte, n)
	_, _ = r.Read(out)
	return out
}

// zipBuilder writes a zip whose entries are deflated or stored as asked.
type zipBuilder struct {
	t   testing.TB
	buf bytes.Buffer
	zw  *zip.Writer
}

func newZip(t testing.TB) *zipBuilder {
	z := &zipBuilder{t: t}
	z.zw = zip.NewWriter(&z.buf)
	return z
}

func (z *zipBuilder) add(name string, data []byte, method uint16) {
	z.t.Helper()
	w, err := z.zw.CreateHeader(&zip.FileHeader{Name: name, Method: method})
	if err != nil {
		z.t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		z.t.Fatal(err)
	}
}

func (z *zipBuilder) bytes() []byte {
	z.t.Helper()
	if err := z.zw.Close(); err != nil {
		z.t.Fatal(err)
	}
	return z.buf.Bytes()
}

// pad adds stored noise until the archive is size bytes long, give or take
// the directory.
func (z *zipBuilder) pad(size int) {
	z.t.Helper()
	if err := z.zw.Flush(); err != nil {
		z.t.Fatal(err)
	}
	if room := size - z.buf.Len() - 4096; room > 0 {
		z.add("media/ambience.ogg", noise(99, room), zip.Store)
	}
}

func marshal(t testing.TB, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// imageWorld is a zip of scenes that each show a different picture of the
// largest size an asset may have. The first is noise, so it is in the upload
// byte for byte and takes the whole image budget; the others are zeros behind
// a PNG header, a few kilobytes zipped and 32 MiB each once the converter asks
// for them. Padded to size with a stored file no document refers to.
func imageWorld(t testing.TB, size, images, densePages int) []byte {
	t.Helper()
	z := newZip(t)
	var docs []obj
	for i := range images {
		src := fmt.Sprintf("maps/level%02d.png", i)
		// Pins keep every scene whatever its picture turns out to be.
		docs = append(docs, scene(fmt.Sprintf("s%015d", i), fmt.Sprintf("Scene %d", i), src, fvtt.OwnershipObserver,
			note("n", "", "Spot", 2000, 2000)))
		img := bigPNG(int(fvtt.MaxAssetBytes))
		if i == 0 {
			copy(img[8:], noise(1, len(img)-8))
			z.add(src, img, zip.Store)
		} else {
			z.add(src, img, zip.Deflate)
		}
	}
	// Markup as dense as it gets, one page each past the size where the
	// converter stops reading; thirty of them fill the reader's budget for
	// decoded text. The serial keeps the texts apart, as a real world's are,
	// and the unlabelled link makes each be converted twice.
	dense := strings.Repeat("a<br>", (600<<10)/5)
	for i := range densePages {
		id := fmt.Sprintf("j%015d", i)
		docs = append(docs, journal(id, fmt.Sprintf("Journal %d", i), fvtt.OwnershipObserver,
			page("p", "Page", fmt.Sprintf("<p>%d @UUID[JournalEntry.j%015d]</p>", i, (i+1)%densePages)+dense)))
	}
	// One file each: together they are past what one document may be.
	for i, d := range docs {
		z.add(fmt.Sprintf("data/doc%04d.json", i), marshal(t, d), zip.Deflate)
	}
	z.pad(size)
	return z.bytes()
}

// measureUpload converts one upload under the sampler and reports the peak.
func measureUpload(t *testing.T, name string, data []byte) (uint64, *bundle.Bundle, []bundle.Notice) {
	t.Helper()
	if int64(len(data)) > foundry.MaxUploadBytes {
		t.Fatalf("%s: fixture is %d bytes, over the upload cap", name, len(data))
	}
	uploads := []bundle.Upload{{Filename: "world.zip", Data: data}}
	var (
		b       *bundle.Bundle
		notices []bundle.Notice
		err     error
	)
	start := time.Now()
	peak := heapPeak(func() { b, notices, err = foundry.ConvertUpload(context.Background(), uploads, nil) })
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	t.Logf("%-28s upload %5.1f MiB  peak HeapInuse %6.1f MiB  %v  notices %v",
		name, float64(len(data))/(1<<20), float64(peak)/(1<<20), time.Since(start).Round(time.Millisecond), notices)
	runtime.KeepAlive(uploads)
	return peak, b, notices
}

// TestMemoryContractFullScale measures ConvertUpload on the worst uploads the
// caps allow, at the real 64 MiB. It allocates several hundred megabytes and
// is run by hand:
//
//	FOUNDRY_FULL_SCALE=1 go test -run TestMemoryContractFullScale -v ./internal/foundry/
func TestMemoryContractFullScale(t *testing.T) {
	if os.Getenv("FOUNDRY_FULL_SCALE") == "" {
		t.Skip("set FOUNDRY_FULL_SCALE=1 to measure the import's memory at the 64 MiB cap")
	}
	size := int(foundry.MaxUploadBytes)
	for _, tc := range []struct {
		name  string
		build func() []byte
	}{
		// Eight is what fvtt lets a World inflate (256 MiB) at 32 MiB apiece.
		{"maximum-size images", func() []byte { return imageWorld(t, size, 8, 0) }},
		{"images and dense text", func() []byte { return imageWorld(t, size, 8, 30) }},
		{"one image, many scenes", func() []byte { return sharedImageWorld(t, size, 5000) }},
		{"dense text only", func() []byte { return imageWorld(t, size, 0, 30) }},
	} {
		data := tc.build()
		peak, b, _ := measureUpload(t, tc.name, data)
		if peak > memoryContract {
			t.Errorf("%s: peak HeapInuse %d MiB, over the %d MiB contract", tc.name, peak>>20, memoryContract>>20)
		}
		checkBundle(t, b, nil)
	}
}

// sharedImageWorld is thousands of scenes showing one maximum-size picture.
func sharedImageWorld(t testing.TB, size, scenes int) []byte {
	t.Helper()
	z := newZip(t)
	img := bigPNG(int(fvtt.MaxAssetBytes))
	copy(img[8:], noise(2, len(img)-8))
	z.add("maps/world.png", img, zip.Store)
	docs := make([]obj, 0, scenes)
	for i := range scenes {
		docs = append(docs, scene(fmt.Sprintf("s%015d", i), "Scene", "maps/world.png", fvtt.OwnershipObserver))
	}
	z.add("data/documents.json", marshal(t, docs), zip.Deflate)
	z.pad(size)
	return z.bytes()
}

// TestMemoryContract is the same measurement at a size the default suite can
// afford: half the upload, three pictures of the largest size and a few dense
// pages. What it bounds is the part that does not shrink with the upload —
// the asset the reader holds, the encoded image, the parse tree of a dense
// page and the garbage between collections — so a regression there (an image
// held twice, a text converted whole, garbage left to pile up) shows without
// the full run.
//
// Not parallel: it samples the heap of the whole process.
func TestMemoryContract(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates a few hundred megabytes")
	}
	const pages = 6
	data := imageWorld(t, int(foundry.MaxUploadBytes)/2, 3, pages)
	peak, b, notices := measureUpload(t, "half scale", data)
	// The full-scale run holds that much more of upload than this one, and
	// measures some 270 MiB; 320 leaves room for a noisy run and still fails
	// when any of the above comes back.
	const limit = 320<<20 - (64<<20)/2
	if peak > limit {
		t.Errorf("peak HeapInuse %d MiB, over %d MiB", peak>>20, limit>>20)
	}
	if imageCount(b) != 1 || noticeCount(notices, "foundry_images_over_budget") != 2 {
		t.Errorf("%d images, notices %+v; want the first picture and two over budget", imageCount(b), notices)
	}
	if noticeCount(notices, "foundry_text_truncated") != pages {
		t.Errorf("notices %+v; want all %d dense pages cut", notices, pages)
	}
}
