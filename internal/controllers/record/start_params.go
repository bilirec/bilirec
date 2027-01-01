package record

import (
	"time"

	"github.com/bilirec/bilirec/internal/modules/bilibili"
	"github.com/bilirec/bilirec/internal/services/recorder"
	"github.com/gofiber/fiber/v3"
)

type resolvedStartParams struct {
	durationMinutes        int
	hasStreamProfile       bool
	streamProfilesFromJSON []string
	hasQn                  bool
	qn                     int
	onlyAudio              bool
	recordDanmaku          bool
	recordSubtitle         bool
	deleteOldestOnLowDisk  bool
}

func parseStartRecordingParams(ctx fiber.Ctx) (resolvedStartParams, error) {
	if !ctx.HasBody() {
		return resolvedStartParams{}, fiber.NewError(fiber.StatusBadRequest, "无效的请求数据")
	}
	var req StartRecordingRequest
	if err := ctx.Bind().Body(&req); err != nil {
		return resolvedStartParams{}, fiber.NewError(fiber.StatusBadRequest, "无效的请求数据")
	}
	return resolvedFromStartRecordingRequest(req), nil
}

func resolvedFromStartRecordingRequest(req StartRecordingRequest) resolvedStartParams {
	p := resolvedStartParams{}
	if req.DurationMinutes != nil {
		p.durationMinutes = *req.DurationMinutes
	}
	if req.Qn != nil {
		p.hasQn = true
		p.qn = *req.Qn
	}
	if req.OnlyAudio != nil {
		p.onlyAudio = *req.OnlyAudio
	}
	if req.RecordDanmaku != nil {
		p.recordDanmaku = *req.RecordDanmaku
	}
	if req.RecordSubtitle != nil {
		p.recordSubtitle = *req.RecordSubtitle
	}
	if req.DeleteOldestOnLowDisk != nil {
		p.deleteOldestOnLowDisk = *req.DeleteOldestOnLowDisk
	}
	if req.StreamProfiles != nil {
		p.hasStreamProfile = true
		p.streamProfilesFromJSON = *req.StreamProfiles
	}
	return p
}

func recordStartOptionsFromResolved(p resolvedStartParams) ([]recorder.RecordStartOption, error) {
	var startArgs []recorder.RecordStartOption
	switch {
	case p.durationMinutes == -1:
		startArgs = []recorder.RecordStartOption{recorder.WithDuration(0)}
	case p.durationMinutes > 0:
		startArgs = []recorder.RecordStartOption{recorder.WithDuration(time.Duration(p.durationMinutes) * time.Minute)}
	}

	streamOptions := []bilibili.GetStreamURLsOption{}
	if p.hasStreamProfile {
		profiles, parseErr := bilibili.NormalizeStreamProfiles(p.streamProfilesFromJSON)
		if parseErr != nil {
			return nil, fiber.NewError(fiber.StatusBadRequest, "无效的 stream_profiles 参数")
		}
		if len(profiles) > 0 {
			streamOptions = append(streamOptions, bilibili.WithProfiles(profiles...))
		}
	}

	if p.hasQn {
		streamOptions = append(streamOptions, bilibili.WithQn(bilibili.Quality(p.qn)))
	}
	if p.onlyAudio {
		streamOptions = append(streamOptions, bilibili.WithOnlyAudio(true))
	}

	startArgs = append(startArgs, recorder.WithStreamOptions(streamOptions...))

	if p.recordDanmaku {
		startArgs = append(startArgs, recorder.WithRecordDanmaku(true))
	}
	if p.recordSubtitle {
		startArgs = append(startArgs, recorder.WithRecordSubtitle(true))
	}
	if p.deleteOldestOnLowDisk {
		startArgs = append(startArgs, recorder.WithDeleteOldestOnLowDisk(true))
	}

	return startArgs, nil
}
