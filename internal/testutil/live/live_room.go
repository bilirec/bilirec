package live

import (
	"context"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	envLiveRoomID  = "BILIBILI_TEST_ROOM_ID"
	envLiveRoomIDs = "BILIBILI_TEST_ROOM_IDS"
)

// LiveRoomID returns one live room ID, preferring environment overrides when set.
// It skips the test if no live rooms can be obtained from the live room provider.
func LiveRoomID(tb testing.TB) int {
	tb.Helper()
	ids := LiveRoomIDs(tb, 1)
	if len(ids) == 0 {
		tb.Skip("no live room ids available")
	}
	tb.Logf("using live room id: %d", ids[0])
	return ids[0]
}

// LiveRoomIDs returns n live room IDs, shuffling the cached provider pool.
// If environment overrides are set, they are used first.
func LiveRoomIDs(tb testing.TB, n int) []int {
	tb.Helper()
	if n <= 0 {
		return nil
	}

	if ids, ok := parseEnvRoomIDs(tb, n); ok {
		return ids
	}

	pool, err := defaultProvider.roomIDs(context.Background())
	if err != nil {
		tb.Skipf("failed to fetch live room ids: %v", err)
	}
	if len(pool) == 0 {
		tb.Skip("no live room ids available")
	}

	shuffled := append([]int(nil), pool...)
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	r.Shuffle(len(shuffled), func(i, j int) {
		shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
	})

	ids := expandRoomIDs(shuffled, n)
	tb.Logf("will use these room ids: %v", ids)
	return ids
}

func parseEnvRoomIDs(tb testing.TB, n int) ([]int, bool) {
	tb.Helper()
	if raw := strings.TrimSpace(os.Getenv(envLiveRoomIDs)); raw != "" {
		ids := parseRoomIDList(tb, raw)
		if len(ids) == 0 {
			tb.Fatalf("%s did not contain any valid room ids", envLiveRoomIDs)
		}
		return expandRoomIDs(ids, n), true
	}

	if n == 1 {
		if raw := strings.TrimSpace(os.Getenv(envLiveRoomID)); raw != "" {
			id := parseRoomID(tb, raw, envLiveRoomID)
			return []int{id}, true
		}
	}

	return nil, false
}

func expandRoomIDs(ids []int, n int) []int {
	if n <= len(ids) {
		return append([]int(nil), ids[:n]...)
	}

	result := make([]int, 0, n)
	for len(result) < n {
		result = append(result, ids[len(result)%len(ids)])
	}
	return result
}

func parseRoomIDList(tb testing.TB, raw string) []int {
	tb.Helper()
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t'
	})
	ids := make([]int, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		ids = append(ids, parseRoomID(tb, part, envLiveRoomIDs))
	}
	return ids
}

func parseRoomID(tb testing.TB, raw, source string) int {
	tb.Helper()
	id, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || id <= 0 {
		tb.Fatalf("invalid room id in %s: %q", source, raw)
	}
	return id
}
