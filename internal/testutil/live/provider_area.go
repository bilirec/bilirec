package live

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	areaListEndpoint = "https://api.live.bilibili.com/room/v1/Area/getList"
	areaRoomEndpoint = "https://api.live.bilibili.com/room/v1/Area/getRoomList"
	areaPageSize     = 50
	areaMaxPages     = 2
	areaSortType     = "online"
	areaFetchTimeout = 90 * time.Second
	areaUserAgent    = "Mozilla/5.0 (compatible; bilirec/1.0; +https://github.com/bilirec/bilirec)"
)

type areaProvider struct{}

type areaListResponse struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    []areaEntry `json:"data"`
}

type areaEntry struct {
	ID int `json:"id"`
}

type areaRoomListResponse struct {
	Code    int        `json:"code"`
	Message string     `json:"message"`
	Data    []areaRoom `json:"data"`
}

type areaRoom struct {
	RoomID int `json:"roomid"`
}

func (areaProvider) roomIDs(ctx context.Context) ([]int, error) {
	ctx, cancel := context.WithTimeout(ctx, areaFetchTimeout)
	defer cancel()

	parents, err := fetchParentAreaIDs(ctx)
	if err != nil {
		return nil, err
	}

	seen := make(map[int]struct{})
	ids := make([]int, 0, len(parents)*areaPageSize)
	for _, parentID := range parents {
		for page := 1; page <= areaMaxPages; page++ {
			pageIDs, err := fetchAreaRoomPage(ctx, parentID, page)
			if err != nil {
				return nil, err
			}
			for _, id := range pageIDs {
				if id <= 0 {
					continue
				}
				if _, ok := seen[id]; ok {
					continue
				}
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
			if len(pageIDs) < areaPageSize {
				break
			}
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("分区房间列表未返回有效的直播间 ID")
	}
	return ids, nil
}

func fetchParentAreaIDs(ctx context.Context) ([]int, error) {
	var body areaListResponse
	if err := getJSON(ctx, areaListEndpoint, &body); err != nil {
		return nil, err
	}
	if body.Code != 0 {
		return nil, fmt.Errorf("分区列表 API 返回 code %d: %s", body.Code, body.Message)
	}

	ids := make([]int, 0, len(body.Data))
	for _, area := range body.Data {
		if area.ID > 0 {
			ids = append(ids, area.ID)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("分区列表 API 未返回任何父分区")
	}
	return ids, nil
}

func fetchAreaRoomPage(ctx context.Context, parentID, page int) ([]int, error) {
	query := url.Values{}
	query.Set("parent_area_id", strconv.Itoa(parentID))
	query.Set("area_id", "0")
	query.Set("page", strconv.Itoa(page))
	query.Set("page_size", strconv.Itoa(areaPageSize))
	query.Set("sort_type", areaSortType)

	var body areaRoomListResponse
	if err := getJSON(ctx, areaRoomEndpoint+"?"+query.Encode(), &body); err != nil {
		return nil, fmt.Errorf("分区 %d 第 %d 页: %w", parentID, page, err)
	}
	if body.Code != 0 {
		return nil, fmt.Errorf("分区 %d 第 %d 页 API 返回 code %d: %s", parentID, page, body.Code, body.Message)
	}

	ids := make([]int, 0, len(body.Data))
	for _, room := range body.Data {
		ids = append(ids, room.RoomID)
	}
	return ids, nil
}

func getJSON(ctx context.Context, rawURL string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", areaUserAgent)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("API 返回状态 %s", resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(dest)
}
