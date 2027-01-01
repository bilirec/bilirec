package record

type (
	BatchRoomIDsRequest struct {
		RoomIDs []int `json:"room_ids"`
	}

	StartRecordingRequest struct {
		DurationMinutes       *int      `json:"duration_minutes"`
		Qn                    *int      `json:"qn"`
		OnlyAudio             *bool     `json:"only_audio"`
		RecordDanmaku         *bool     `json:"record_danmaku"`
		RecordSubtitle        *bool     `json:"record_subtitle"`
		StreamProfiles        *[]string `json:"stream_profiles"`
		DeleteOldestOnLowDisk *bool     `json:"delete_oldest_on_low_disk"`
	}

	StopResult struct {
		RoomId  int  `json:"room_id"`
		Success bool `json:"success"`
	}
)
