package state

import (
	"testing"

	"github.com/juanfont/headscale/hscontrol/types"
	"github.com/stretchr/testify/require"
	"tailscale.com/tailcfg"
)

// TestHostinfoPeerVisibleEqual verifies that NetInfo-only churn is treated as
// peer-invisible (so it does not trigger a full node re-send), while changes
// to peer-rendered fields are not.
func TestHostinfoPeerVisibleEqual(t *testing.T) {
	base := &tailcfg.Hostinfo{
		Hostname: "host-a",
		OS:       "linux",
		NetInfo: &tailcfg.NetInfo{
			PreferredDERP: 1,
			DERPLatency:   map[string]float64{"1": 0.010},
		},
	}

	nodeWith := func(hi *tailcfg.Hostinfo) types.NodeView {
		return (&types.Node{ID: 1, Hostname: "host-a", Hostinfo: hi}).View()
	}

	tests := []struct {
		name     string
		old      *tailcfg.Hostinfo
		newHI    *tailcfg.Hostinfo
		wantSame bool
	}{
		{
			name:     "identical",
			old:      base,
			newHI:    base.Clone(),
			wantSame: true,
		},
		{
			name: "netinfo latency churn only",
			old:  base,
			newHI: &tailcfg.Hostinfo{
				Hostname: "host-a",
				OS:       "linux",
				NetInfo: &tailcfg.NetInfo{
					PreferredDERP: 1,
					// Different latency map, same everything peers see.
					DERPLatency: map[string]float64{"1": 0.042, "2": 0.099},
				},
			},
			wantSame: true,
		},
		{
			name: "preferred derp change is peer-invisible here (carried by DERP patch)",
			old:  base,
			newHI: &tailcfg.Hostinfo{
				Hostname: "host-a",
				OS:       "linux",
				NetInfo:  &tailcfg.NetInfo{PreferredDERP: 2},
			},
			wantSame: true,
		},
		{
			name: "hostname change is peer-visible",
			old:  base,
			newHI: &tailcfg.Hostinfo{
				Hostname: "host-b",
				OS:       "linux",
				NetInfo:  base.NetInfo.Clone(),
			},
			wantSame: false,
		},
		{
			name: "os change is peer-visible",
			old:  base,
			newHI: &tailcfg.Hostinfo{
				Hostname: "host-a",
				OS:       "windows",
				NetInfo:  base.NetInfo.Clone(),
			},
			wantSame: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := hostinfoPeerVisibleEqual(nodeWith(tt.old), tt.newHI)
			require.Equal(t, tt.wantSame, got)
		})
	}
}

// TestBuildMapRequestChangeResponse verifies the broadcast-type selection:
// peer-visible Hostinfo → full node update; endpoint/DERP-only → patch;
// nothing peer-observable → empty (no fan-out).
func TestBuildMapRequestChangeResponse(t *testing.T) {
	node := (&types.Node{ID: 7, Hostname: "n7"}).View()

	t.Run("peer-visible hostinfo -> full node update", func(t *testing.T) {
		c, err := buildMapRequestChangeResponse(7, node, true, false, false)
		require.NoError(t, err)
		require.False(t, c.IsEmpty())
		require.Equal(t, "peers", c.Type())
	})

	t.Run("endpoint-only -> patch", func(t *testing.T) {
		c, err := buildMapRequestChangeResponse(7, node, false, true, false)
		require.NoError(t, err)
		require.Equal(t, "patch", c.Type())
	})

	t.Run("derp-only -> patch", func(t *testing.T) {
		c, err := buildMapRequestChangeResponse(7, node, false, false, true)
		require.NoError(t, err)
		require.Equal(t, "patch", c.Type())
	})

	t.Run("nothing peer-visible -> empty, no fan-out", func(t *testing.T) {
		c, err := buildMapRequestChangeResponse(7, node, false, false, false)
		require.NoError(t, err)
		require.True(t, c.IsEmpty())
	})
}
