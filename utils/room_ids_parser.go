package utils

import (
	"encoding/json"
	"fmt"
)

// ParseRoomIDs reads room IDs from a JSON object {"room_ids":[1,2,3]}.
func ParseRoomIDs(body []byte) ([]int, error) {
	if len(body) == 0 {
		return nil, fmt.Errorf("缺少 room_ids 请求内容")
	}
	var payload struct {
		RoomIDs *[]int `json:"room_ids"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("无效的 JSON 请求体")
	}
	if payload.RoomIDs == nil {
		return nil, fmt.Errorf("缺少 room_ids 请求内容")
	}
	return *payload.RoomIDs, nil
}
