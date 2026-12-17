package dag

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

var fuzzWritePool = []string{
	"pkg/a/",
	"pkg/a/file1.go",
	"pkg/a/sub/file2.go",
	"pkg/b/",
	"pkg/b/file.go",
	"pkg/ab/file.go",
	"pkg/c/x.go",
	"cmd/app/main.go",
	".",
}

func FuzzDAG(f *testing.F) {
	f.Add([]byte{3, 0, 1, 2, 0x05, 0x10})
	f.Add([]byte{4, 1, 2, 3, 4, 0xff, 0xaa, 0x55})
	f.Add([]byte{5, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8})
	f.Add([]byte{6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 0 {
			return
		}
		n := int(data[0]%8) + 1 // 1..8 nodes
		bp := &Blueprint{
			Version:        "1",
			Name:           "fuzz-dag",
			MaxConcurrency: int(data[0]%4) + 1,
			Nodes:          make([]NodeSpec, n),
		}

		idx := 1
		nextByte := func() byte {
			if idx >= len(data) {
				return 0
			}
			b := data[idx]
			idx++
			return b
		}

		for i := 0; i < n; i++ {
			wsCount := int(nextByte() % 3)
			ws := make([]string, 0, wsCount)
			for w := 0; w < wsCount; w++ {
				ws = append(ws, fuzzWritePool[int(nextByte())%len(fuzzWritePool)])
			}
			bp.Nodes[i] = NodeSpec{
				ID:       fmt.Sprintf("N%d", i),
				WriteSet: ws,
			}
		}

		// Populate directed edges from remaining fuzz bytes (cycles allowed).
		for i := 0; i < n; i++ {
			edgeMask := nextByte()
			for j := 0; j < n; j++ {
				if (edgeMask & (1 << uint(j))) != 0 {
					bp.Nodes[i].DependsOn = append(bp.Nodes[i].DependsOn, fmt.Sprintf("N%d", j))
				}
			}
		}

		expectedCycle := hasCycleOracle(bp)
		order, err := TopoSort(bp)
		if expectedCycle {
			require.Error(t, err)
			require.True(t, errors.Is(err, ErrCycleDetected), "cycle graph must return ErrCycleDetected, got %v", err)
			_, runErr := NewScheduler(Options{
				Runner: func(context.Context, NodeSpec) (string, error) { return "", nil },
			}).Run(context.Background(), bp)
			require.True(t, errors.Is(runErr, ErrCycleDetected))
			return
		}

		require.NoError(t, err)
		require.Len(t, order, n)

		// Verify valid topological ordering.
		pos := make(map[string]int, n)
		for i, node := range order {
			pos[node.ID] = i
		}
		for _, node := range bp.Nodes {
			for _, dep := range node.DependsOn {
				require.Less(t, pos[dep], pos[node.ID], "dependency %s must precede %s", dep, node.ID)
			}
		}

		// Execute with instrumented concurrent runner and assert Invariant I2 at every instant.
		var (
			mu         sync.Mutex
			active     = make(map[string]NodeSpec, n)
			completed  = make(map[string]bool, n)
			runCounts  = make(map[string]int, n)
			i2Violated bool
			depBroken  bool
		)

		scheduler := NewScheduler(Options{
			MaxConcurrency: bp.MaxConcurrency,
			Runner: func(ctx context.Context, node NodeSpec) (string, error) {
				mu.Lock()
				for _, peer := range active {
					if WriteSetsOverlap(node.WriteSet, peer.WriteSet) {
						i2Violated = true
					}
				}
				for _, dep := range node.DependsOn {
					if !completed[dep] {
						depBroken = true
					}
				}
				active[node.ID] = node
				runCounts[node.ID]++
				mu.Unlock()

				runtime.Gosched()

				mu.Lock()
				for id, peer := range active {
					if id != node.ID && WriteSetsOverlap(node.WriteSet, peer.WriteSet) {
						i2Violated = true
					}
				}
				delete(active, node.ID)
				completed[node.ID] = true
				mu.Unlock()
				return "ok", nil
			},
		})

		res, runErr := scheduler.Run(context.Background(), bp)
		require.NoError(t, runErr)
		require.False(t, i2Violated, "Invariant I2 violated: overlapping write_set nodes ran concurrently")
		require.False(t, depBroken, "dependency order violated during concurrent execution")
		require.Len(t, res.Nodes, n)
		for _, node := range bp.Nodes {
			require.Equal(t, 1, runCounts[node.ID], "node %s must execute exactly once", node.ID)
		}
	})
}

// hasCycleOracle is an independent DFS 3-color cycle detector used to cross-check Kahn's algorithm.
func hasCycleOracle(bp *Blueprint) bool {
	adj := make(map[string][]string, len(bp.Nodes))
	for _, n := range bp.Nodes {
		adj[n.ID] = n.DependsOn
	}
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	color := make(map[string]int, len(bp.Nodes))
	var dfs func(string) bool
	dfs = func(u string) bool {
		color[u] = visiting
		for _, v := range adj[u] {
			if color[v] == visiting {
				return true
			}
			if color[v] == unvisited && dfs(v) {
				return true
			}
		}
		color[u] = visited
		return false
	}
	for _, n := range bp.Nodes {
		if color[n.ID] == unvisited && dfs(n.ID) {
			return true
		}
	}
	return false
}
