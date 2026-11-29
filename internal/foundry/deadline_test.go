package foundry_test

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// slowUpload is an upload that takes a good while to convert: pages pages of
// sixteen kilobytes of marker characters.
func slowUpload(t testing.TB, pages int) []bundle.Upload {
	t.Helper()
	body := strings.Repeat("~~a~~ *b* ", (16<<10)/10)
	docs := make([]obj, pages)
	for i := range docs {
		docs[i] = page(fmt.Sprintf("p%d", i), "P", body)
	}
	z := newZip(t)
	z.add("d/j.json", marshal(t, journal("j000000000000000", "J", fvtt.OwnershipObserver, docs...)), zip.Deflate)
	return []bundle.Upload{{Filename: "world.zip", Data: z.bytes()}}
}

// TestConversionDeadline: no upload holds the import slot for longer than the
// conversion is given, whatever it contains. One that is not done by then is
// stopped where it stands — between two pages, not at the end — and refused
// with a code of its own.
func TestConversionDeadline(t *testing.T) {
	t.Parallel()
	const pages = 400
	uploads := slowUpload(t, pages)

	t.Run("refused when the time is up", func(t *testing.T) {
		t.Parallel()
		// Converting 6 MiB of marker characters takes some thirty times as
		// long as reading them, so a time that doubles from a millisecond
		// is over in the middle of the pages at one step or another,
		// however fast the machine: that is the step looked at.
		for within := time.Millisecond; ; within *= 2 {
			start := time.Now()
			b, _, work, err := foundry.ConvertUploadWithin(context.Background(), uploads, nil, within)
			took := time.Since(start)
			if err == nil {
				t.Fatalf("converted within %v; no deadline fell between two pages", within)
			}
			var upErr *bundle.UploadError
			if !errors.As(err, &upErr) || upErr.Code != "foundry_too_slow" || b != nil {
				t.Fatalf("err = %v (bundle %v), want a refusal with the code foundry_too_slow", err, b != nil)
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, bundle.ErrTooLarge) {
				t.Fatalf("err = %v; the refusal must read as the upload's fault and nothing else", err)
			}
			if work.Conversions == 0 {
				continue // over while the upload was still being read
			}
			if work.Conversions >= pages {
				t.Errorf("all %d pages were converted before the deadline was looked at", work.Conversions)
			}
			// One page more, the Edges and the way out: not the rest of
			// the upload.
			// (On a machine that is busy with other tests the clock says
			// little; it is asked when time is held tight, see timed.)
			if timed() && took > within+250*time.Millisecond {
				t.Errorf("given %v, it stopped after %v", within, took)
			}
			t.Logf("given %v: stopped after %v and %d of %d pages", within, took, work.Conversions, pages)
			break
		}
	})
	t.Run("already up before the read", func(t *testing.T) {
		t.Parallel()
		_, _, work, err := foundry.ConvertUploadWithin(context.Background(), uploads, nil, time.Nanosecond)
		if uploadCode(err) != "foundry_too_slow" || work.Conversions != 0 {
			t.Errorf("err = %v after %d conversions, want foundry_too_slow and none", err, work.Conversions)
		}
	})
	t.Run("a request that goes away is not the upload's fault", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, _, err := foundry.ConvertUploadWithin(ctx, uploads, nil, time.Minute)
		var upErr *bundle.UploadError
		if !errors.Is(err, context.Canceled) || errors.As(err, &upErr) {
			t.Errorf("err = %v, want context.Canceled and no upload error", err)
		}
	})
	t.Run("nor is a deadline of the request's own", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
		defer cancel()
		<-ctx.Done()
		_, _, _, err := foundry.ConvertUploadWithin(ctx, uploads, nil, time.Minute)
		var upErr *bundle.UploadError
		if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &upErr) {
			t.Errorf("err = %v, want context.DeadlineExceeded and no upload error", err)
		}
	})
	t.Run("in time", func(t *testing.T) {
		t.Parallel()
		b, _, work, err := foundry.ConvertUploadWithin(context.Background(), slowUpload(t, 4), nil, 0)
		if err != nil || b == nil || work.Conversions != 4 {
			t.Errorf("err = %v after %d conversions", err, work.Conversions)
		}
	})
	t.Run("default", func(t *testing.T) {
		t.Parallel()
		if foundry.ConvertTimeout != 20*time.Second {
			t.Errorf("a conversion is given %v", foundry.ConvertTimeout)
		}
	})
}
