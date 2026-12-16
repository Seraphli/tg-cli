package cmd

import (
	"testing"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/gotd/td/tg"
)

func TestBuildSortedCommands(t *testing.T) {
	base := []tg.BotCommand{
		{Command: "alpha", Description: "Alpha"},
		{Command: "beta", Description: "Beta"},
		{Command: "gamma", Description: "Gamma"},
		{Command: "delta", Description: "Delta"},
	}
	pinned := []string{"gamma", "alpha"}
	emptyCounts := map[string]int{}
	emptyCustom := map[string]stores.CustomCmd{}

	t.Run("pinned entries appear first in exact pinned order", func(t *testing.T) {
		result := buildSortedCommands(base, pinned, emptyCounts, emptyCustom)
		// First two must be the pinned ones in order: gamma, alpha
		if result[0].Command != "gamma" {
			t.Errorf("expected result[0]=gamma, got %s", result[0].Command)
		}
		if result[1].Command != "alpha" {
			t.Errorf("expected result[1]=alpha, got %s", result[1].Command)
		}
	})

	t.Run("non-pinned entries sorted by count descending", func(t *testing.T) {
		counts := map[string]int{
			"delta": 10,
			"beta":  5,
		}
		result := buildSortedCommands(base, pinned, counts, emptyCustom)
		// After pinned (gamma, alpha), remaining are beta and delta sorted by count desc
		// delta(10) before beta(5)
		if result[2].Command != "delta" {
			t.Errorf("expected result[2]=delta, got %s", result[2].Command)
		}
		if result[3].Command != "beta" {
			t.Errorf("expected result[3]=beta, got %s", result[3].Command)
		}
	})

	t.Run("ties within non-pinned group use original base registration order", func(t *testing.T) {
		// beta is index 1, delta is index 3 — both count 0, so beta comes first
		result := buildSortedCommands(base, pinned, emptyCounts, emptyCustom)
		// After pinned (gamma=2, alpha=0), remaining order by index: beta(1) before delta(3)
		if result[2].Command != "beta" {
			t.Errorf("expected result[2]=beta, got %s", result[2].Command)
		}
		if result[3].Command != "delta" {
			t.Errorf("expected result[3]=delta, got %s", result[3].Command)
		}
	})

	t.Run("unknown pinned names are silently skipped", func(t *testing.T) {
		unknownPinned := []string{"nonexistent", "gamma"}
		result := buildSortedCommands(base, unknownPinned, emptyCounts, emptyCustom)
		// Only gamma is a valid pinned entry; first must be gamma
		if result[0].Command != "gamma" {
			t.Errorf("expected result[0]=gamma, got %s", result[0].Command)
		}
		// Total base entries count must equal len(base)
		baseCount := 0
		for _, r := range result {
			for _, b := range base {
				if r.Command == b.Command {
					baseCount++
					break
				}
			}
		}
		if baseCount != len(base) {
			t.Errorf("expected %d base entries, got %d", len(base), baseCount)
		}
	})

	t.Run("all counts zero preserves base order for non-pinned", func(t *testing.T) {
		noPinned := []string{}
		result := buildSortedCommands(base, noPinned, emptyCounts, emptyCustom)
		// With no pinned and all counts zero, order must match base order
		for i, b := range base {
			if result[i].Command != b.Command {
				t.Errorf("expected result[%d]=%s, got %s", i, b.Command, result[i].Command)
			}
		}
	})
}
