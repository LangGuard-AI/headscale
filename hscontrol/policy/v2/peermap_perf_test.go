package v2

import (
	"fmt"
	"math/rand"
	"runtime"
	"testing"

	"github.com/juanfont/headscale/hscontrol/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// perfTestUser is a throwaway user for the peer-map perf/correctness tests.
// The policy used here authorises by static CIDR, not by user/group, so the
// compiled matchers do not depend on the node set — which is exactly the
// precondition IncrementalPeerMap relies on.
func perfTestUser() types.User {
	return types.User{Model: gorm.Model{ID: 1}, Name: "perf", Email: "perf@headscale.net"}
}

// partitionedPolicy splits the tailnet into two /16 blocks that can only see
// within their own block. Because the rules reference fixed prefixes rather
// than users or groups, the matchers are constant while nodes are added,
// removed, or moved between blocks by changing their IP.
const partitionedPolicy = `{
	"acls": [
		{"action": "accept", "src": ["100.64.0.0/16"], "dst": ["100.64.0.0/16:*"]},
		{"action": "accept", "src": ["100.65.0.0/16"], "dst": ["100.65.0.0/16:*"]}
	]
}`

// partitionIP returns a unique IPv4 in the block selected by partition (0 or
// 1). seq disambiguates addresses within a block.
func partitionIP(partition, seq int) string {
	base := 64 + (partition % 2)
	return fmt.Sprintf("100.%d.%d.%d", base, (seq/250)%250, (seq%250)+1)
}

func partitionNode(id types.NodeID, partition, seq int, user types.User) *types.Node {
	n := node(
		fmt.Sprintf("node%d", id),
		partitionIP(partition, seq),
		fmt.Sprintf("fd7a:115c:a1e0::%x", uint64(id)),
		user,
	)
	n.ID = id

	return n
}

// buildPartitionedNodes creates n nodes split evenly across the two blocks.
func buildPartitionedNodes(n int, user types.User) types.Nodes {
	nodes := make(types.Nodes, 0, n)
	for i := range n {
		id := types.NodeID(i + 1) //nolint:gosec // test
		nodes = append(nodes, partitionNode(id, i%2, i, user))
	}

	return nodes
}

// peerSet normalises a peer map to id -> set(peer ids) so results can be
// compared for set-equivalence regardless of slice order or the presence of
// empty rows.
func peerSet(m map[types.NodeID][]types.NodeView) map[types.NodeID]map[types.NodeID]bool {
	out := make(map[types.NodeID]map[types.NodeID]bool, len(m))
	for id, peers := range m {
		if len(peers) == 0 {
			continue
		}

		s := make(map[types.NodeID]bool, len(peers))
		for _, p := range peers {
			s[p.ID()] = true
		}

		out[id] = s
	}

	return out
}

func requirePeerMapsEqual(t *testing.T, want, got map[types.NodeID][]types.NodeView) {
	t.Helper()
	require.Equal(t, peerSet(want), peerSet(got))
}

// TestBuildPeerMapParallelMatchesSerial verifies that the parallel scan
// (n >= peerMapParallelThreshold, GOMAXPROCS > 1) yields the same peer map as
// the serial scan. It computes the map once with GOMAXPROCS pinned to 1
// (serial path) and once with the test's normal parallelism (parallel path).
func TestBuildPeerMapParallelMatchesSerial(t *testing.T) {
	if runtime.NumCPU() < 2 {
		t.Skip("needs >= 2 CPUs to exercise the parallel path")
	}

	user := perfTestUser()
	// Above peerMapParallelThreshold so the parallel path is taken.
	nodes := buildPartitionedNodes(peerMapParallelThreshold+128, user)

	pm, err := NewPolicyManager([]byte(partitionedPolicy), types.Users{user}, nodes.ViewSlice())
	require.NoError(t, err)

	prev := runtime.GOMAXPROCS(1)
	serial := pm.BuildPeerMap(nodes.ViewSlice())
	runtime.GOMAXPROCS(prev)

	if prev < 2 {
		runtime.GOMAXPROCS(2)
		defer runtime.GOMAXPROCS(prev)
	}

	parallel := pm.BuildPeerMap(nodes.ViewSlice())

	requirePeerMapsEqual(t, serial, parallel)

	// Sanity: the partition means every node has peers but not the whole
	// tailnet, so the map is neither empty nor complete.
	require.NotEmpty(t, peerSet(serial))
}

// TestIncrementalPeerMapEquivalence is the correctness guard for the
// incremental peer-map optimisation. It applies a long random sequence of
// node additions, deletions, and cross-partition IP moves — all changes that
// leave the policy matchers untouched — and asserts after every step that
// IncrementalPeerMap produces a set-equivalent result to a full BuildPeerMap
// over the same node set.
func TestIncrementalPeerMapEquivalence(t *testing.T) {
	user := perfTestUser()

	const (
		initial = 40
		steps   = 400
	)

	// Deterministic RNG for reproducibility.
	rng := rand.New(rand.NewSource(0xBADC0FFEE)) //nolint:gosec // test determinism, not crypto

	nodes := buildPartitionedNodes(initial, user)
	byID := make(map[types.NodeID]*types.Node, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}

	pm, err := NewPolicyManager([]byte(partitionedPolicy), types.Users{user}, nodes.ViewSlice())
	require.NoError(t, err)

	slice := func() types.Nodes {
		out := make(types.Nodes, 0, len(byID))
		for _, n := range byID {
			out = append(out, n)
		}

		return out
	}

	nextID := types.NodeID(initial + 1)
	seq := initial + 1

	// prev is always the last full (canonical) peer map, mirroring how the
	// NodeStore feeds the previous snapshot's peers into the incremental
	// builder.
	prev := pm.BuildPeerMap(slice().ViewSlice())

	for step := range steps {
		var changed []types.NodeID

		switch op := rng.Intn(3); op {
		case 0: // add a node in a random partition
			id := nextID
			nextID++
			n := partitionNode(id, rng.Intn(2), seq, user)
			seq++
			byID[id] = n
			changed = append(changed, id)
		case 1: // delete a random node (keep at least a handful)
			if len(byID) > 4 {
				ids := idsOf(byID)
				victim := ids[rng.Intn(len(ids))]
				delete(byID, victim)
				changed = append(changed, victim)
			}
		case 2: // move a random node to the other partition (IP change)
			ids := idsOf(byID)
			target := ids[rng.Intn(len(ids))]
			n := byID[target]
			// Flip partition by regenerating the IP in the other block.
			cur := 0
			if n.IPv4 != nil && n.IPv4.As4()[1] == 65 {
				cur = 1
			}
			moved := partitionNode(target, (cur+1)%2, seq, user)
			seq++
			byID[target] = moved
			changed = append(changed, target)
		}

		cur := slice()
		full := pm.BuildPeerMap(cur.ViewSlice())
		incr := pm.IncrementalPeerMap(cur.ViewSlice(), prev, changed)

		requirePeerMapsEqual(t, full, incr)

		prev = full

		_ = step
	}
}

func idsOf(m map[types.NodeID]*types.Node) []types.NodeID {
	ids := make([]types.NodeID, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}

	return ids
}

// BenchmarkBuildPeerMapScale measures the full O(n^2) peer-map build at a few
// tailnet sizes. Run with -cpu=1,4,8 to compare the serial scan (GOMAXPROCS=1)
// against the parallel scan (GOMAXPROCS>1):
//
//	go test ./hscontrol/policy/v2 -run '^$' -bench BuildPeerMapScale -cpu=1,4,8
func BenchmarkBuildPeerMapScale(b *testing.B) {
	user := perfTestUser()

	for _, n := range []int{500, 1000, 2000} {
		nodes := buildPartitionedNodes(n, user)

		pm, err := NewPolicyManager([]byte(partitionedPolicy), types.Users{user}, nodes.ViewSlice())
		require.NoError(b, err)

		view := nodes.ViewSlice()

		b.Run(fmt.Sprintf("nodes=%d", n), func(b *testing.B) {
			b.ReportAllocs()

			for range b.N {
				_ = pm.BuildPeerMap(view)
			}
		})
	}
}

// BenchmarkIncrementalVsFull compares recomputing the peer map from scratch
// against the incremental update for a single changed node, at scale.
func BenchmarkIncrementalVsFull(b *testing.B) {
	user := perfTestUser()

	for _, n := range []int{1000, 2000, 5000} {
		nodes := buildPartitionedNodes(n, user)

		pm, err := NewPolicyManager([]byte(partitionedPolicy), types.Users{user}, nodes.ViewSlice())
		require.NoError(b, err)

		view := nodes.ViewSlice()
		prev := pm.BuildPeerMap(view)
		changed := []types.NodeID{nodes[n/2].ID}

		b.Run(fmt.Sprintf("full/nodes=%d", n), func(b *testing.B) {
			b.ReportAllocs()

			for range b.N {
				_ = pm.BuildPeerMap(view)
			}
		})

		b.Run(fmt.Sprintf("incremental/nodes=%d", n), func(b *testing.B) {
			b.ReportAllocs()

			for range b.N {
				_ = pm.IncrementalPeerMap(view, prev, changed)
			}
		})
	}
}
