package deliver

import (
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/asheswook/topictree/internal/golden"
	"github.com/asheswook/topictree/internal/jsstr"
	"github.com/asheswook/topictree/internal/tree"
)

func TestDeliveryGolden(t *testing.T) {
	type packetOptions struct {
		MessageID        string `json:"message_id"`
		Selection        string
		Cap              *int
		CombinedMaxBytes *int
		Existing         string
		Pending          []string
		Present          []string
	}
	var fixture struct {
		State tree.Snapshot
		Docs  map[string]string
		UTF8  []struct {
			Text  string
			Bytes int
		}
		Order []struct {
			Name, Query string
			Selected    []string
			Cap         int
			Want        struct{ IDs, Rules []string }
		}
		Budgets []struct {
			Name   string
			IDs    []string
			Budget *int
			Want   BudgetedResult
		}
		Packets []struct {
			Name, Query, Want, Error string
			Selected                 []string
			Options                  packetOptions
			Bytes                    int
		}
	}
	golden.Load(t, "delivery.json", &fixture)
	for _, tc := range fixture.UTF8 {
		if got := UTF8Bytes(tc.Text); got != tc.Bytes {
			t.Errorf("UTF8Bytes(%q) = %d, want %d", tc.Text, got, tc.Bytes)
		}
	}
	for _, tc := range fixture.Order {
		t.Run("order/"+tc.Name, func(t *testing.T) {
			got := OrderV3(fixture.State, tc.Selected, tc.Query, fixture.Docs, tc.Cap)
			if diff := cmp.Diff(tc.Want.IDs, got.IDs); diff != "" {
				t.Errorf("OrderV3 ids mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.Want.Rules, got.Rules); diff != "" {
				t.Errorf("OrderV3 rules mismatch (-want +got):\n%s", diff)
			}
		})
	}
	for _, tc := range fixture.Budgets {
		t.Run("budget/"+tc.Name, func(t *testing.T) {
			var budget []int
			if tc.Budget != nil {
				budget = append(budget, *tc.Budget)
			}
			if diff := cmp.Diff(tc.Want, Budgeted(tc.IDs, fixture.Docs, budget...)); diff != "" {
				t.Errorf("Budgeted(%v) mismatch (-want +got):\n%s", tc.IDs, diff)
			}
		})
	}
	for _, tc := range fixture.Packets {
		t.Run("packet/"+tc.Name, func(t *testing.T) {
			opt := tc.Options
			packet, err := TreeDeliveryPacket(fixture.State, tc.Selected, tc.Query, fixture.Docs, DeliveryOptions{
				MessageID: opt.MessageID, Selection: opt.Selection, Cap: opt.Cap, CombinedMaxBytes: opt.CombinedMaxBytes,
				Existing: opt.Existing, Pending: stringSet(opt.Pending), Present: stringSet(opt.Present),
			})
			if tc.Error != "" {
				want := map[string]error{"invalid_tree_combined_budget": ErrInvalidTreeCombinedBudget, "tree_budget_exhausted": ErrTreeBudgetExhausted}[tc.Error]
				if want == nil || !errors.Is(err, want) || err.Error() != tc.Error {
					t.Errorf("TreeDeliveryPacket error = %v, want %q", err, tc.Error)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := RenderTreePacket(packet)
			if got != tc.Want {
				var i int
				for i < min(len(got), len(tc.Want)) && got[i] == tc.Want[i] {
					i++
				}
				t.Errorf("packet differs at byte %d:\n got %q\nwant %q", i, got[max(0, i-16):min(i+48, len(got))], tc.Want[max(0, i-16):min(i+48, len(tc.Want))])
			}
			if UTF8Bytes(got) != tc.Bytes {
				t.Errorf("UTF8Bytes(packet) = %d, want %d", UTF8Bytes(got), tc.Bytes)
			}
		})
	}
}

func TestUTF8BytesOnUTF16Slices(t *testing.T) {
	high, low := jsstr.Slice("😀", 0, 1), jsstr.Slice("😀", 1)
	for text, want := range map[string]int{high: 3, low: 3, high + low: 4, low + high: 6} {
		if got := UTF8Bytes(text); got != want {
			t.Errorf("UTF8Bytes(%q) = %d; want %d", text, got, want)
		}
	}
}
