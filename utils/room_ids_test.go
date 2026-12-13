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

func TestParseDelimitedListStrings(t *testing.T) {
	values, err := ParseDelimitedList("tags", "alpha, beta", []byte(``), nil, func(raw any) (string, error) {
		value, ok := raw.(string)
		if !ok {
			return "", nil
		}
		return value, nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"alpha", "beta"}, values)
}

func TestParseIntList(t *testing.T) {
	values, err := ParseIntList("ids", "7, 8", nil)
	require.NoError(t, err)
	require.Equal(t, []int{7, 8}, values)
}
