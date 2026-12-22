package traefikllmgateway

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// jointLiveLongShare is the lower bound of the live requests whose ask is over askTextCap 1024:
// the ge16k size bucket alone, 1375 of 2960 on the busiest pod.
const jointLiveLongShare = 1375.0 / 2960.0

type jointCount struct{ n, t0, t1, t2, under, over, lost float64 }

func (c *jointCount) add(rank, minTier, maxTier, base int, weight float64) {
	c.n += weight
	switch rank {
	case 0:
		c.t0 += weight
	case 1:
		c.t1 += weight
	default:
		c.t2 += weight
	}
	if rank < minTier {
		c.under += weight
	}
	if rank > maxTier {
		c.over += weight
	}
	if rank < base {
		c.lost += weight
	}
}

func (c jointCount) row() string {
	pct := func(v float64) float64 { return 100 * v / c.n }
	return fmt.Sprintf("n=%-6.0f tiers=%4.1f/%4.1f/%4.1f under=%4.1f%% over=%4.1f%% belowOffOff=%4.1f%%",
		c.n, pct(c.t0), pct(c.t1), pct(c.t2), pct(c.under), pct(c.over), pct(c.lost))
}

var jointClasses = []string{"all turns", "new ask", "easy follow-up", "hard follow-up"}

func jointClassesOf(turn pinTurn) []string {
	switch {
	case turn.kind == "ask":
		return []string{"all turns", "new ask"}
	case turn.kind == "followup" && turn.minTier == 2:
		return []string{"all turns", "hard follow-up"}
	case turn.kind == "followup":
		return []string{"all turns", "easy follow-up"}
	}
	return []string{"all turns"}
}

// jointWrapped puts each ask beside filler, on alternating sides, so it is over the live cap.
func jointWrapped(asks []pinAsk) []pinAsk {
	out := make([]pinAsk, len(asks))
	for i, a := range asks {
		filler := longAskFillers[i%len(longAskFillers)].text
		if i%2 == 0 {
			a.text = filler + a.text
		} else {
			a.text = a.text + "\n\n" + filler
		}
		out[i] = a
	}
	return out
}

func jointLongAsks(t *testing.T) []pinAsk {
	t.Helper()
	var out []pinAsk
	for _, fx := range loadRouterFixturesGlob(t, evalLongAskGlob) {
		msgs, _ := fx.Request["messages"].([]any)
		require.Len(t, msgs, 1)
		msg, _ := msgs[0].(map[string]any)
		text, ok := msg["content"].(string)
		require.True(t, ok)
		out = append(out, pinAsk{text: text, minTier: fx.MinTier, maxTier: fx.MaxTier})
	}
	return out
}

type jointArm struct{ tail, pin bool }

var jointArms = []jointArm{{false, false}, {true, false}, {false, true}, {true, true}}

func jointReplay(t *testing.T, mins [3]int, arm jointArm, convs [][]pinTurn) []smartClassification {
	t.Helper()
	rt := pinRouter(t, mins, func(c *SmartRouterSessionConfig) { c.PinIgnoresMargin = &arm.pin })
	rt.askTextCap, rt.askTextTail = longAskLiveCap, arm.tail
	var out []smartClassification
	for _, conv := range convs {
		ranks, _ := pinReplay(rt, conv)
		out = append(out, ranks...)
	}
	return out
}

// TestRouterJointTailPinReport logs the four on/off pairs of askTextTail and session.pinIgnoresMargin.
// It replays 600 conversations per set, so it runs only with ROUTER_JOINT_REPORT set.
func TestRouterJointTailPinReport(t *testing.T) {
	t.Parallel()
	if os.Getenv("ROUTER_JOINT_REPORT") == "" {
		t.Skip("set ROUTER_JOINT_REPORT=1 for the report")
	}
	older := pinAsks(t)
	sets := []struct {
		name  string
		convs [][]pinTurn
	}{
		{"short asks", pinConversationsFrom(older, 600)},
		{"wrapped asks", pinConversationsFrom(jointWrapped(older), 600)},
		{"long-ask set", pinConversationsFrom(jointLongAsks(t), 600)},
	}
	weights := map[string]float64{"short asks": 1 - jointLiveLongShare, "wrapped asks": jointLiveLongShare}
	for _, l := range evalLayouts {
		var b strings.Builder
		weighted := map[jointArm]map[string]*jointCount{}
		for _, set := range sets {
			var turns []pinTurn
			for _, conv := range set.convs {
				turns = append(turns, conv...)
			}
			base := jointReplay(t, l.mins, jointArms[0], set.convs)
			for _, arm := range jointArms {
				got := jointReplay(t, l.mins, arm, set.convs)
				require.Len(t, got, len(turns))
				tally := map[string]*jointCount{}
				if weighted[arm] == nil {
					weighted[arm] = map[string]*jointCount{}
				}
				for i, turn := range turns {
					for _, name := range jointClassesOf(turn) {
						if tally[name] == nil {
							tally[name] = &jointCount{}
						}
						tally[name].add(got[i].rank, turn.minTier, turn.maxTier, base[i].rank, 1)
						if w, ok := weights[set.name]; ok {
							if weighted[arm][name] == nil {
								weighted[arm][name] = &jointCount{}
							}
							weighted[arm][name].add(got[i].rank, turn.minTier, turn.maxTier, base[i].rank, w)
						}
					}
				}
				for _, name := range jointClasses {
					require.NotNil(t, tally[name], name)
					fmt.Fprintf(&b, "  %-13s tail=%-5t pin=%-5t %-15s %s\n", set.name, arm.tail, arm.pin, name, tally[name].row())
				}
			}
		}
		for _, arm := range jointArms {
			for _, name := range jointClasses {
				fmt.Fprintf(&b, "  %-13s tail=%-5t pin=%-5t %-15s %s\n", "live-weighted", arm.tail, arm.pin, name, weighted[arm][name].row())
			}
		}
		t.Logf("layout %s:\n%s", l.name, b.String())
	}
}
