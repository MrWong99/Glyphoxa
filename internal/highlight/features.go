package highlight

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/MrWong99/Glyphoxa/internal/tape"
	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
)

const (
	// voicedRMSFloor distinguishes active speech/laughter from quiet room noise
	// when computing 1-second peak-to-baseline ratios and multi-speaker overlap.
	voicedRMSFloor = 0.015
	// baselineEMAAlpha controls how slowly each Speaker Lane's baseline RMS
	// adapts to sustained speech so sudden laughter/shouts stand out as spikes.
	baselineEMAAlpha = 0.25
	// spikeRatioThreshold is the minimum peak-to-baseline ratio (with RMS >=
	// spikeRMSMin) that flags a vocal excitement spike.
	spikeRatioThreshold = 1.8
	spikeRMSMin         = 0.08
	// loudPeakRMS flags an unmistakable vocal burst even on a lane's very first
	// window before a multi-window baseline exists.
	loudPeakRMS = 0.25
	// overlapRatioThreshold flags simultaneous multi-speaker excitement/laughter.
	overlapRatioThreshold = 0.15
	// maxBucketsPerLane bounds per-lane 1-second bucket memory during long
	// stretches without a classification pass.
	maxBucketsPerLane = 180
)

// frameFeature is the cheap per-frame audio summary the PCM tap computes inline
// (on the audio-loop goroutine) and hands to the worker: the sum of squared
// normalized samples (for RMS energy), the zero-crossing count (a rough
// voiced/excited-delivery proxy), the sample count, the Speaker Lane
// (ADR-0050), and the 1-second bucket timestamp. It carries aggregates, not the
// samples, so the worker folds it in O(1) without touching the PCM buffer.
type frameFeature struct {
	lane       string
	sumSquares float64
	zeroCross  int
	samples    int
	atSec      int64
}

// computeFrameFeature summarizes one decoded PCM frame. It only reads the frame's
// samples (no allocation, no mutation), so it is safe to run inline on the audio
// loop before the frame is handed to the tap mailbox.
func computeFrameFeature(f audio.Frame) frameFeature {
	s := f.Samples()
	ff := frameFeature{lane: f.Speaker(), samples: len(s)}
	for i, v := range s {
		x := float64(v) / 32768.0
		ff.sumSquares += x * x
		if i > 0 && (s[i-1] < 0) != (v < 0) {
			ff.zeroCross++
		}
	}
	return ff
}

// bucketEnergy accumulates one lane's squared energy inside a single 1-second
// wall-clock bucket so brief laughs/shouts are not diluted across a 30s window.
type bucketEnergy struct {
	sumSquares float64
	samples    int
}

func (b bucketEnergy) rms() float64 {
	if b.samples <= 0 {
		return 0
	}
	return math.Sqrt(b.sumSquares / float64(b.samples))
}

// laneAccum accumulates one lane's audio energy since the last classification
// and maintains a persistent slow EMA baseline RMS across windows.
type laneAccum struct {
	sumSquares  float64
	zeroCross   int
	samples     int
	buckets     map[int64]*bucketEnergy
	baselineRMS float64
	hasBaseline bool
}

// featureSummary is the structured audio-excitement output handed to the
// prompt builder and smart activity gate.
type featureSummary struct {
	Text          string
	HasAudioSpike bool
	HasOverlap    bool
	MaxPeakRatio  float64
	OverlapRatio  float64
}

// featureState is the worker-owned per-lane accumulator set. It is touched only by
// the single worker goroutine, so it needs no lock.
type featureState map[string]*laneAccum

// fold accumulates one frame's features into its lane and 1-second bucket.
func (fs featureState) fold(ff frameFeature, fallbackSec int64) {
	a := fs[ff.lane]
	if a == nil {
		if len(fs) >= 32 {
			// Defensive bound against runaway synthetic lane IDs.
			return
		}
		a = &laneAccum{buckets: make(map[int64]*bucketEnergy)}
		fs[ff.lane] = a
	}
	a.sumSquares += ff.sumSquares
	a.zeroCross += ff.zeroCross
	a.samples += ff.samples

	sec := ff.atSec
	if sec == 0 {
		sec = fallbackSec
	}
	b := a.buckets[sec]
	if b == nil {
		if len(a.buckets) >= maxBucketsPerLane {
			// Evict the oldest bucket so memory stays strictly bounded.
			var oldest int64
			first := true
			for k := range a.buckets {
				if first || k < oldest {
					oldest = k
					first = false
				}
			}
			delete(a.buckets, oldest)
		}
		b = &bucketEnergy{}
		a.buckets[sec] = b
	}
	b.sumSquares += ff.sumSquares
	b.samples += ff.samples
}

// hasExcitementHint peeks at the current un-summarized window without resetting
// it, reporting whether a vocal peak spike or multi-speaker overlap has already
// occurred since the last classification pass.
func (fs featureState) hasExcitementHint() bool {
	bucketSpeakers := make(map[int64]int)
	for _, a := range fs {
		if a.samples == 0 {
			continue
		}
		var peak float64
		for sec, b := range a.buckets {
			r := b.rms()
			if r > peak {
				peak = r
			}
			if r >= voicedRMSFloor {
				bucketSpeakers[sec]++
			}
		}
		if peak >= loudPeakRMS {
			return true
		}
		if a.hasBaseline && a.baselineRMS > 0 && peak >= spikeRMSMin && peak/a.baselineRMS >= spikeRatioThreshold {
			return true
		}
	}
	active, overlap := 0, 0
	for _, n := range bucketSpeakers {
		active++
		if n >= 2 {
			overlap++
		}
	}
	return overlap >= 1 && active > 0 && float64(overlap)/float64(active) >= overlapRatioThreshold
}

// summarize renders the per-lane windowed peak-to-baseline RMS spikes and
// multi-speaker overlap accumulated since the last call, then RESETS the
// per-window accumulators (keeping each lane's slow baseline EMA across
// windows). Lanes are sorted by id for a deterministic prompt (ADR-0021).
func (fs featureState) summarize(resolveSpeaker func(string) string) featureSummary {
	var b strings.Builder
	b.WriteString("Audio energy since last check:\n")

	lanes := make([]string, 0, len(fs))
	for lane, a := range fs {
		if a.samples > 0 {
			lanes = append(lanes, lane)
		}
	}
	if len(lanes) == 0 {
		b.WriteString("(no audio captured)\n")
		return featureSummary{Text: b.String()}
	}
	sort.Strings(lanes)

	bucketSpeakers := make(map[int64]int)
	var out featureSummary

	for _, lane := range lanes {
		a := fs[lane]
		rms := math.Sqrt(a.sumSquares / float64(a.samples))
		zcr := float64(a.zeroCross) / float64(a.samples)

		// Process 1-second buckets in ascending chronological order for deterministic
		// baseline EMA updates.
		secs := make([]int64, 0, len(a.buckets))
		for sec := range a.buckets {
			secs = append(secs, sec)
		}
		sort.Slice(secs, func(i, j int) bool { return secs[i] < secs[j] })

		priorBaseline := a.baselineRMS
		hadPrior := a.hasBaseline
		var peakRMS float64
		var voicedSum float64
		var voicedCount int
		for _, sec := range secs {
			r := a.buckets[sec].rms()
			if r > peakRMS {
				peakRMS = r
			}
			if r >= voicedRMSFloor {
				bucketSpeakers[sec]++
				voicedSum += r
				voicedCount++
			}
		}

		refBaseline := priorBaseline
		if !hadPrior {
			if voicedCount > 0 {
				refBaseline = voicedSum / float64(voicedCount)
			} else {
				refBaseline = rms
			}
		}

		ratio := 1.0
		if refBaseline > 0 {
			ratio = peakRMS / refBaseline
		}
		if ratio > out.MaxPeakRatio {
			out.MaxPeakRatio = ratio
		}
		spike := (hadPrior && ratio >= spikeRatioThreshold && peakRMS >= spikeRMSMin) || peakRMS >= loudPeakRMS
		if spike {
			out.HasAudioSpike = true
		}

		// Update persistent slow baseline EMA from this window's voiced 1s buckets.
		for _, sec := range secs {
			r := a.buckets[sec].rms()
			if r < voicedRMSFloor {
				continue
			}
			if !a.hasBaseline {
				a.baselineRMS = r
				a.hasBaseline = true
			} else {
				a.baselineRMS = (1-baselineEMAAlpha)*a.baselineRMS + baselineEMAAlpha*r
			}
		}

		label := laneLabel(lane, resolveSpeaker)
		if spike {
			fmt.Fprintf(&b, "- %s: RMS %.3f, peak 1s %.3f (%.1fx baseline, SPIKE), zero-crossing rate %.3f\n", label, rms, peakRMS, ratio, zcr)
		} else {
			fmt.Fprintf(&b, "- %s: RMS %.3f, peak 1s %.3f (%.1fx baseline), zero-crossing rate %.3f\n", label, rms, peakRMS, ratio, zcr)
		}

		// Reset per-window accumulators; preserve baselineRMS/hasBaseline.
		a.sumSquares = 0
		a.zeroCross = 0
		a.samples = 0
		clear(a.buckets)
	}

	activeSecs, overlapSecs := 0, 0
	for _, count := range bucketSpeakers {
		activeSecs++
		if count >= 2 {
			overlapSecs++
		}
	}
	if activeSecs > 0 {
		out.OverlapRatio = float64(overlapSecs) / float64(activeSecs)
		if overlapSecs >= 1 && out.OverlapRatio >= overlapRatioThreshold {
			out.HasOverlap = true
			fmt.Fprintf(&b, "- Multi-speaker overlap: %d%% (%d/%d active seconds — simultaneous laughter/reaction)\n",
				int(math.Round(out.OverlapRatio*100)), overlapSecs, activeSecs)
		} else if overlapSecs > 0 {
			fmt.Fprintf(&b, "- Multi-speaker overlap: %d%% (%d/%d active seconds)\n",
				int(math.Round(out.OverlapRatio*100)), overlapSecs, activeSecs)
		}
	}

	out.Text = b.String()
	return out
}

// laneLabel renders a lane id for the prompt: the agent (TTS) lane as "Agent",
// a resolved Speaker name when a resolver is wired (never leaking raw Discord
// snowflakes), or "Speaker <id>" / "Speaker" when unmapped.
func laneLabel(lane string, resolveSpeaker func(string) string) string {
	switch lane {
	case "":
		return "Speaker"
	case tape.AgentLaneID:
		return "Agent"
	default:
		if resolveSpeaker != nil {
			if name := strings.TrimSpace(resolveSpeaker(lane)); name != "" {
				return name
			}
		}
		return "Speaker " + lane
	}
}
