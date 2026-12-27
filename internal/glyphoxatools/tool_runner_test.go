package glyphoxatools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

func TestBuiltinRegistryMatchesGlyphoxaTools(t *testing.T) {
	reg := tool.BuiltinRegistry(tool.Deps{})
	var voiceCount int
	for _, spec := range AllSpecs() {
		tl, ok := reg.Get(spec.Name)
		if spec.DisallowVoice {
			if ok {
				t.Errorf("delete tool %q must not be registered in pkg/tool.BuiltinRegistry", spec.Name)
			}
			continue
		}
		voiceCount++
		if !ok {
			t.Fatalf("voice tool %q missing from pkg/tool.BuiltinRegistry", spec.Name)
		}
		if tl.ReadOnly() != spec.ReadOnly {
			t.Errorf("%s: ReadOnly=%v, want %v", spec.Name, tl.ReadOnly(), spec.ReadOnly)
		}
		if tool.IsButlerOnly(spec.Name) != spec.GMOnly {
			t.Errorf("%s: tool.IsButlerOnly=%v, want GMOnly=%v", spec.Name, tool.IsButlerOnly(spec.Name), spec.GMOnly)
		}
		dw, isDW := tl.(tool.DirectWrite)
		wantDW := !spec.ReadOnly
		if (isDW && dw.DirectWrite()) != wantDW {
			t.Errorf("%s: DirectWrite=%v, want %v", spec.Name, isDW && dw.DirectWrite(), wantDW)
		}
		if tl.Description() != spec.Description {
			t.Errorf("%s: Description drifted between pkg/tool and internal/glyphoxatools", spec.Name)
		}
		if string(tl.InputSchema()) != string(spec.InputSchema) {
			t.Errorf("%s: InputSchema drifted between pkg/tool and internal/glyphoxatools", spec.Name)
		}
	}
	if voiceCount != 23 {
		t.Fatalf("voice tool count = %d, want 23", voiceCount)
	}
}

func TestToolRunnerDefaultsFailClosedAndRunsHelp(t *testing.T) {
	svc := New(Deps{})
	runner := svc.ToolRunner()
	if runner == nil {
		t.Fatal("ToolRunner returned nil for non-nil Service")
	}

	// Empty caller defaults fail-closed to SurfaceVoice + IsGM=false.
	out, err := runner.Execute(context.Background(), tool.GlyphoxaCaller{}, ToolHelp, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("glyphoxa_help via ToolRunner: %v", err)
	}
	if out == "" {
		t.Fatal("glyphoxa_help returned empty output")
	}

	// Delete tool refused on default SurfaceVoice caller.
	_, err = runner.Execute(context.Background(), tool.GlyphoxaCaller{IsGM: true}, ToolDeleteAgent, json.RawMessage(`{"target":"x"}`))
	if !errors.Is(err, ErrVoiceDeleteForbidden) {
		t.Fatalf("delete_agent with empty Surface = %v, want ErrVoiceDeleteForbidden", err)
	}

	// GM-only tool refused when IsGM=false.
	_, err = runner.Execute(context.Background(), tool.GlyphoxaCaller{}, ToolListProposals, json.RawMessage(`{}`))
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("list_proposals with IsGM=false = %v, want ErrForbidden", err)
	}

	// Invalid UUID on caller rejected cleanly.
	_, err = runner.Execute(context.Background(), tool.GlyphoxaCaller{CampaignID: "not-a-uuid"}, ToolHelp, json.RawMessage(`{}`))
	if !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("invalid campaign_id = %v, want ErrInvalidArgs", err)
	}
}
