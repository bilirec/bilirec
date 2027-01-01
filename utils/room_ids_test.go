package utils

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseRoomIDsFromBodyArray(t *testing.T) {
	_, err := ParseRoomIDs([]byte(`[1,2,3]`))
	require.Error(t, err)
}

func TestParseRoomIDsFromBodyObject(t *testing.T) {
	ids, err := ParseRoomIDs([]byte(`{"room_ids":[4,5,6]}`))
	require.NoError(t, err)
	require.Equal(t, []int{4, 5, 6}, ids)
}

func TestParseRoomIDsRejectsLegacyKeys(t *testing.T) {
	_, err := ParseRoomIDs([]byte(`{"roomIDs":[4,5,6]}`))
	require.Error(t, err)
}

func TestParseRoomIDsEmptyArray(t *testing.T) {
	ids, err := ParseRoomIDs([]byte(`{"room_ids":[]}`))
	require.NoError(t, err)
	require.Empty(t, ids)
}

func TestParseRoomIDsBodyError(t *testing.T) {
	_, err := ParseRoomIDs([]byte(`{"room_ids":`))
	require.Error(t, err)
}
