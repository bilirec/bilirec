package room

type LiveInfo struct {
	RoomId int  `json:"room_id"`
	IsLive bool `json:"is_live"`
}

type ResolveRoomIDResponse struct {
	QueryID int `json:"query_id"`
	RoomID  int `json:"room_id"`
	ShortID int `json:"short_id"`
}

type BatchRoomIDsRequest struct {
	RoomIDs []int `json:"room_ids"`
}

type SubscribeStatus struct {
	RoomId       int  `json:"room_id"`
	IsSubscribed bool `json:"is_subscribed"`
}

type SubscribeList struct {
	RoomIds []int `json:"room_ids"`
}

type RoomConfigResponse struct {
	RoomId                int      `json:"room_id"`
	AutoRecord            bool     `json:"auto_record"`
	Notify                bool     `json:"notify"`
	RecordDurationMinutes int      `json:"record_duration_minutes"`
	Qn                    int      `json:"qn"`
	OnlyAudio             bool     `json:"only_audio"`
	RecordDanmaku         bool     `json:"record_danmaku"`
	RecordSubtitle        bool     `json:"record_subtitle"`
	StreamProfiles        []string `json:"stream_profiles"`
	DeleteOldestOnLowDisk bool     `json:"delete_oldest_on_low_disk"`
}

type UpdateRoomConfigRequest struct {
	AutoRecord            bool     `json:"auto_record"`
	Notify                bool     `json:"notify"`
	RecordDurationMinutes int      `json:"record_duration_minutes"`
	Qn                    int      `json:"qn"`
	OnlyAudio             bool     `json:"only_audio"`
	RecordDanmaku         bool     `json:"record_danmaku"`
	RecordSubtitle        bool     `json:"record_subtitle"`
	StreamProfiles        []string `json:"stream_profiles"`
	DeleteOldestOnLowDisk bool     `json:"delete_oldest_on_low_disk"`
}
