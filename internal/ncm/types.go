package ncm

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type FlexID string

func (f *FlexID) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		*f = ""
		return nil
	}
	if s[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		*f = FlexID(value)
		return nil
	}
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = FlexID(s)
		return nil
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*f = FlexID(fmt.Sprint(value))
	return nil
}

func (f FlexID) String() string {
	return string(f)
}

type Artist struct {
	ID         FlexID `json:"id"`
	OriginalID int64  `json:"originalId"`
	Name       string `json:"name"`
}

type Album struct {
	ID         FlexID `json:"id"`
	OriginalID int64  `json:"originalId"`
	Name       string `json:"name"`
}

type Track struct {
	ID               string          `json:"id"`
	OriginalID       int64           `json:"originalId"`
	Name             string          `json:"name"`
	Duration         int64           `json:"duration"`
	PlayFlag         bool            `json:"playFlag"`
	Visible          bool            `json:"visible"`
	PrivateCloudSong bool            `json:"privateCloudSong"`
	VIPFlag          bool            `json:"vipFlag"`
	Liked            bool            `json:"liked"`
	SongFee          int             `json:"songFee"`
	PCID             FlexID          `json:"pcId"`
	Album            Album           `json:"album"`
	Artists          []Artist        `json:"artists"`
	FullArtists      []Artist        `json:"fullArtists"`
	Raw              json.RawMessage `json:"-"`
}

func (t Track) ArtistNames() []string {
	artists := t.FullArtists
	if len(artists) == 0 {
		artists = t.Artists
	}
	seen := map[string]bool{}
	names := make([]string, 0, len(artists))
	for _, artist := range artists {
		name := strings.TrimSpace(artist.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

func (t Track) ArtistsJSON() string {
	data, err := json.Marshal(t.ArtistNames())
	if err != nil {
		return "[]"
	}
	return string(data)
}

func (t Track) AlbumName() string {
	return strings.TrimSpace(t.Album.Name)
}

func (t Track) Playable() bool {
	return t.PlayFlag && t.Visible
}

type Playlist struct {
	ID              string `json:"id"`
	OriginalID      int64  `json:"originalId"`
	Name            string `json:"name"`
	Describe        string `json:"describe"`
	TrackCount      int    `json:"trackCount"`
	SpecialType     int    `json:"specialType"`
	PlayCount       int64  `json:"playCount"`
	CreateTime      int64  `json:"createTime"`
	TrackUpdateTime int64  `json:"trackUpdateTime"`
}

type PlaylistsPage struct {
	RecordCount int        `json:"recordCount"`
	Records     []Playlist `json:"records"`
}

type CloudPage struct {
	List      []Track         `json:"list"`
	Cursor    string          `json:"cursor"`
	HasMore   bool            `json:"hasMore"`
	CloudInfo json.RawMessage `json:"cloudInfo"`
}

type RankingEntry struct {
	PlayCount int   `json:"playCount"`
	Score     int   `json:"score"`
	Song      Track `json:"song"`
}

type Lyric struct {
	ID         FlexID `json:"id"`
	SongID     string `json:"songId"`
	Lyric      string `json:"lyric"`
	TransLyric string `json:"transLyric"`
	TxtLyric   string `json:"txtLyric"`
	Romalrc    string `json:"romalrc"`
	NoLyric    bool   `json:"noLyric"`
	PureMusic  bool   `json:"pureMusic"`
}

type HotComment struct {
	ID         FlexID `json:"id"`
	Content    string `json:"content"`
	LikedCount int64  `json:"likedCount"`
}

type HotCommentsPage struct {
	RecordCount int          `json:"recordCount"`
	Records     []HotComment `json:"records"`
}

type CreatedPlaylist struct {
	OriginalID int64  `json:"originalId"`
	ID         string `json:"id"`
}

type LoginStatus struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}
