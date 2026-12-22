package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/navidrome/navidrome/plugins/pdk/go/host"
	"github.com/navidrome/navidrome/plugins/pdk/go/metadata"
	"github.com/navidrome/navidrome/plugins/pdk/go/pdk"
	"github.com/navidrome/navidrome/plugins/pdk/go/scheduler"
	"github.com/navidrome/navidrome/plugins/pdk/go/taskworker"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// resetMocks clears expectations/calls recorded on the shared PDK mock
// instances so each test starts from a clean slate.
func resetMocks() {
	host.ConfigMock.ExpectedCalls, host.ConfigMock.Calls = nil, nil
	host.SchedulerMock.ExpectedCalls, host.SchedulerMock.Calls = nil, nil
	host.SubsonicAPIMock.ExpectedCalls, host.SubsonicAPIMock.Calls = nil, nil
	host.TaskMock.ExpectedCalls, host.TaskMock.Calls = nil, nil
	host.HTTPMock.ExpectedCalls, host.HTTPMock.Calls = nil, nil
	pdk.PDKMock.ExpectedCalls, pdk.PDKMock.Calls = nil, nil
	pdk.PDKMock.On("Log", mock.Anything, mock.Anything).Return().Maybe()

	// subsonicCall always reads all three connection settings up front, even
	// on the no-credentials fallback path - default them to "unset" so
	// individual tests only need to override what they actually care about.
	host.ConfigMock.On("Get", "navidrome_url").Return("", false).Maybe()
	host.ConfigMock.On("Get", "navidrome_user").Return("", false).Maybe()
	host.ConfigMock.On("Get", "navidrome_password").Return("", false).Maybe()

	// startRebuild always reads both per-category allowlists up front -
	// default them to "unset" (= no narrowing) so tests only need to
	// override the one(s) they actually care about.
	host.ConfigMock.On("Get", "genre_allowlist").Return("", false).Maybe()
	host.ConfigMock.On("Get", "mood_allowlist").Return("", false).Maybe()

	// tagLabel always reads the configurable prefix - default to "unset" so
	// tests only need to override it if they're specifically testing that.
	host.ConfigMock.On("Get", "playlist_name_prefix").Return("", false).Maybe()

	// New playlists are filed in a group - default the group settings to "unset".
	host.ConfigMock.On("Get", "playlist_group_moods").Return("", false).Maybe()
	host.ConfigMock.On("Get", "playlist_group_genres").Return("", false).Maybe()
	host.ConfigMock.On("Get", "playlist_group_other").Return("", false).Maybe()

	// startRebuild always reads custom_playlists too - default to "unset"
	// (= no custom playlists defined) so tests only need to override it if
	// they're specifically testing the custom-playlist path.
	host.ConfigMock.On("Get", "custom_playlists").Return("", false).Maybe()
}

// ── Pure logic ───────────────────────────────────────────────────

func TestTitleCase(t *testing.T) {
	require.Equal(t, "New Age", titleCase("new age"))
	require.Equal(t, "Rock", titleCase("rock"))
	require.Equal(t, "Hip Hop", titleCase("hip hop"))
}

func TestTagLabel(t *testing.T) {
	resetMocks()
	require.Equal(t, "AI Chill Mix", tagLabel("mood:chill"))
	require.Equal(t, "AI New Age", tagLabel("genre:new age"))
	require.Equal(t, "AI Untagged", tagLabel("untagged"))
}

func TestTagLabel_UsesConfiguredPrefix(t *testing.T) {
	resetMocks()
	host.ConfigMock.ExpectedCalls, host.ConfigMock.Calls = nil, nil
	host.ConfigMock.On("Get", "playlist_name_prefix").Return("MyMix: ", true).Once()

	require.Equal(t, "MyMix: Chill Mix", tagLabel("mood:chill"))
}

func TestParseList(t *testing.T) {
	require.Equal(t, []string{"genre", "mood"}, parseList("genre, mood"))
	require.Equal(t, []string{"genre"}, parseList("  genre  "))
	require.Empty(t, parseList(""))
}

func TestConfigVocabularyList_NeverConfiguredFallsBackToDefault(t *testing.T) {
	resetMocks()
	host.ConfigMock.ExpectedCalls, host.ConfigMock.Calls = nil, nil       // avoid the blanket defaults below
	host.ConfigMock.On("Get", "genre_allowlist").Return("", false).Once() // key absent entirely

	require.Equal(t, []string{"rock", "pop"}, configVocabularyList("genre_allowlist", "rock, pop"))
}

func TestConfigVocabularyList_ExplicitValueOverridesDefault(t *testing.T) {
	resetMocks()
	host.ConfigMock.ExpectedCalls, host.ConfigMock.Calls = nil, nil
	host.ConfigMock.On("Get", "genre_allowlist").Return("jazz", true).Once()

	require.Equal(t, []string{"jazz"}, configVocabularyList("genre_allowlist", "rock, pop"))
}

func TestConfigVocabularyList_ExplicitlyEmptyMeansNoValues(t *testing.T) {
	resetMocks()
	host.ConfigMock.ExpectedCalls, host.ConfigMock.Calls = nil, nil
	host.ConfigMock.On("Get", "genre_allowlist").Return("", true).Once() // key present but cleared

	require.Empty(t, configVocabularyList("genre_allowlist", "rock, pop"))
}

func TestSelectTracks_AppliesPerArtistCap(t *testing.T) {
	var candidates []taggedTrack
	for i := 0; i < 5; i++ {
		candidates = append(candidates, taggedTrack{ID: "a" + string(rune('0'+i)), Title: "T", Artist: "ArtistA"})
	}
	candidates = append(candidates, taggedTrack{ID: "b1", Title: "T2", Artist: "ArtistB"})

	ids := selectTracks(candidates, 10, 2)

	artistACounts := 0
	for _, id := range ids {
		if id[0] == 'a' {
			artistACounts++
		}
	}
	require.LessOrEqual(t, artistACounts, 2)
	require.Contains(t, ids, "b1")
}

func TestSelectTracks_DedupsSameTitleArtist(t *testing.T) {
	candidates := []taggedTrack{
		{ID: "1", Title: "Same Song", Artist: "Same Artist"},
		{ID: "2", Title: "same song", Artist: "same artist"}, // different casing, same track on another album
		{ID: "3", Title: "Different Song", Artist: "Same Artist"},
	}

	ids := selectTracks(candidates, 10, 0)

	require.Len(t, ids, 2)
}

func TestSelectTracks_RespectsLimit(t *testing.T) {
	var candidates []taggedTrack
	for i := 0; i < 20; i++ {
		candidates = append(candidates, taggedTrack{ID: string(rune('a' + i)), Title: "T", Artist: "Artist" + string(rune('a'+i))})
	}

	ids := selectTracks(candidates, 5, 0)

	require.Len(t, ids, 5)
}

// ── Tag discovery / fetch helpers ────────────────────────────────

func TestFetchAllUserTags(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getAllUserTags.view?").
		Return(`{"subsonic-response":{"userTags":{"tag":["genre:rock","mood:chill"]}}}`, nil).Once()

	tags, err := fetchAllUserTags()

	require.NoError(t, err)
	require.Equal(t, []string{"genre:rock", "mood:chill"}, tags)
}

func songsResponse(total int, ids ...string) string {
	songs := make([]string, len(ids))
	for i, id := range ids {
		songs[i] = fmt.Sprintf(`{"id":%q,"title":%q,"artist":%q}`, id, "Title "+id, "Artist "+id)
	}
	return fmt.Sprintf(`{"subsonic-response":{"songsByUserTag":{"totalCount":%d,"song":[%s]}}}`,
		total, strings.Join(songs, ","))
}

func trackIDs(tracks []taggedTrack) []string {
	ids := make([]string, len(tracks))
	for i, t := range tracks {
		ids[i] = t.ID
	}
	return ids
}

// oldServerResponse is what a server without count/offset/random sends.
const oldServerResponse = `{"subsonic-response":{"songsByUserTag":{"song":[
	{"id":"t1","title":"Song One","artist":"Artist A"},
	{"id":"t2","title":"Song Two","artist":"Artist B"}
]}}}`

func loggedWarnings() int {
	n := 0
	for _, call := range pdk.PDKMock.Calls {
		if call.Method == "Log" && call.Arguments.Get(0) == pdk.LogWarn {
			n++
		}
	}
	return n
}

func TestSampleSize(t *testing.T) {
	require.Equal(t, 600, sampleSize(50, 3))
	require.Equal(t, 500, sampleSize(20, 2), "never below the minimum")
	require.Equal(t, 2000, sampleSize(200, 5), "never above one page")
	require.Equal(t, 1200, sampleSize(300, 0), "no artist cap still scales with the playlist")
}

func TestFetchSongsByTag_AsksForARandomSample(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Achill&count=600&random=true").
		Return(songsResponse(10589, "t1", "t2"), nil).Once()

	tracks, err := fetchSongsByTag("mood:chill", 600)

	require.NoError(t, err)
	require.Equal(t, []taggedTrack{
		{ID: "t1", Title: "Title t1", Artist: "Artist t1"},
		{ID: "t2", Title: "Title t2", Artist: "Artist t2"},
	}, tracks)
	require.Zero(t, loggedWarnings())
}

func TestFetchSongsByTag_OldServerStillWorksAndWarns(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Achill&count=600&random=true").
		Return(oldServerResponse, nil).Once()

	tracks, err := fetchSongsByTag("mood:chill", 600)

	require.NoError(t, err)
	require.Equal(t, []string{"t1", "t2"}, trackIDs(tracks))
	require.Equal(t, 1, loggedWarnings())
}

func TestFetchAllSongsByTag_ReadsEveryPage(t *testing.T) {
	resetMocks()
	for offset, id := range map[int]string{0: "t1", 2000: "t2", 4000: "t3"} {
		host.SubsonicAPIMock.On("Call",
			fmt.Sprintf("getSongsByUserTag.view?tag=mood%%3Achill&count=2000&offset=%d", offset)).
			Return(songsResponse(4001, id), nil).Once()
	}

	tracks, err := fetchAllSongsByTag("mood:chill")

	require.NoError(t, err)
	require.Equal(t, []string{"t1", "t2", "t3"}, trackIDs(tracks))
	host.SubsonicAPIMock.AssertExpectations(t)
}

func TestFetchAllSongsByTag_StopsWhenTheTagFillsExactlyOnePage(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Achill&count=2000&offset=0").
		Return(songsResponse(2000, "t1"), nil).Once()

	_, err := fetchAllSongsByTag("mood:chill")

	require.NoError(t, err)
	host.SubsonicAPIMock.AssertNumberOfCalls(t, "Call", 1)
}

func TestFetchAllSongsByTag_OldServerIsAskedOnlyOnce(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Achill&count=2000&offset=0").
		Return(oldServerResponse, nil).Once()

	tracks, err := fetchAllSongsByTag("mood:chill")

	require.NoError(t, err)
	require.Equal(t, []string{"t1", "t2"}, trackIDs(tracks))
	require.Equal(t, 1, loggedWarnings())
	host.SubsonicAPIMock.AssertNumberOfCalls(t, "Call", 1)
}

func TestFetchAllSongsByTag_FailedPageFailsTheWholeFetch(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Achill&count=2000&offset=0").
		Return(songsResponse(2001, "t1"), nil).Once()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Achill&count=2000&offset=2000").
		Return("", errors.New("boom")).Once()

	tracks, err := fetchAllSongsByTag("mood:chill")

	require.Error(t, err)
	require.Nil(t, tracks)
}

// ── Custom combination playlists ─────────────────────────────────

func TestParseCustomPlaylists_ParsesGenreAndMoodWithOverrides(t *testing.T) {
	defs := parseCustomPlaylists("Workout Rock: genre=rock,metal | mood=energetic,aggressive | size=40 | artist_cap=2")

	require.Len(t, defs, 1)
	require.Equal(t, "Workout Rock", defs[0].Name)
	require.Equal(t, []string{"rock", "metal"}, defs[0].Genres)
	require.Equal(t, []string{"energetic", "aggressive"}, defs[0].Moods)
	require.Equal(t, 40, defs[0].Size)
	require.Equal(t, 2, defs[0].ArtistCap)
	require.True(t, defs[0].ArtistCapSet)
}

func TestParseCustomPlaylists_GenreOnlyIsValid(t *testing.T) {
	defs := parseCustomPlaylists("Just Rock: genre=rock")

	require.Len(t, defs, 1)
	require.Equal(t, []string{"rock"}, defs[0].Genres)
	require.Empty(t, defs[0].Moods)
	require.Zero(t, defs[0].Size)
	require.False(t, defs[0].ArtistCapSet)
}

func TestParseCustomPlaylists_ExplicitZeroArtistCapMeansNoCap(t *testing.T) {
	defs := parseCustomPlaylists("No Cap: mood=chill | artist_cap=0")

	require.Len(t, defs, 1)
	require.True(t, defs[0].ArtistCapSet)
	require.Equal(t, 0, defs[0].ArtistCap)
}

func TestParseCustomPlaylists_SupportsNewlineAndSemicolonSeparators(t *testing.T) {
	defs := parseCustomPlaylists("One: genre=rock\nTwo: mood=chill; Three: genre=jazz")

	require.Len(t, defs, 3)
	require.Equal(t, "One", defs[0].Name)
	require.Equal(t, "Two", defs[1].Name)
	require.Equal(t, "Three", defs[2].Name)
}

func TestParseCustomPlaylists_SkipsEntriesWithoutGenreOrMood(t *testing.T) {
	defs := parseCustomPlaylists("No Criteria: size=40")

	require.Empty(t, defs)
}

func TestParseCustomPlaylists_SkipsEntriesWithoutAName(t *testing.T) {
	defs := parseCustomPlaylists("genre=rock")

	require.Empty(t, defs)
}

func TestParseCustomPlaylists_BlankInputYieldsNoEntries(t *testing.T) {
	require.Empty(t, parseCustomPlaylists(""))
	require.Empty(t, parseCustomPlaylists("   "))
}

func TestRebuildCustomPlaylist_GenreAndMoodAreCombinedWithAnd(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=genre%3Arock&count=2000&offset=0").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":3,"song":[
			{"id":"t1","title":"Rock Only","artist":"A"},
			{"id":"t2","title":"Rock And Energetic","artist":"B"}
		]}}}`, nil).Once()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Aenergetic&count=2000&offset=0").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":3,"song":[
			{"id":"t2","title":"Rock And Energetic","artist":"B"},
			{"id":"t3","title":"Energetic Only","artist":"C"}
		]}}}`, nil).Once()
	host.ConfigMock.On("GetInt", "playlist_size").Return(int64(50), true).Once()
	host.ConfigMock.On("GetInt", "max_tracks_per_artist").Return(int64(3), true).Once()
	host.SubsonicAPIMock.On("Call", "getPlaylists.view?").
		Return(`{"subsonic-response":{"playlists":{"playlist":[]}}}`, nil).Times(2)
	host.ConfigMock.On("Get", "show_dates_in_title").Return("false", true)
	var createdURI string
	host.SubsonicAPIMock.On("Call", mock.MatchedBy(func(uri string) bool {
		if strings.HasPrefix(uri, "createPlaylist?") {
			createdURI = uri
			return true
		}
		return false
	})).Return(`{"subsonic-response":{}}`, nil).Once()

	err := rebuildCustomPlaylist(customPlaylistDef{
		Name:   "Workout Rock",
		Genres: []string{"rock"},
		Moods:  []string{"energetic"},
	})

	require.NoError(t, err)
	require.Contains(t, createdURI, "songId=t2")
	require.NotContains(t, createdURI, "songId=t1")
	require.NotContains(t, createdURI, "songId=t3")
}

func TestRebuildCustomPlaylist_FindsOverlapBeyondTheFirstPage(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=genre%3Arock&count=2000&offset=0").
		Return(songsResponse(1, "t9"), nil).Once()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Aenergetic&count=2000&offset=0").
		Return(songsResponse(2001, "t1"), nil).Once()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Aenergetic&count=2000&offset=2000").
		Return(songsResponse(2001, "t9"), nil).Once()
	host.ConfigMock.On("GetInt", "playlist_size").Return(int64(50), true).Once()
	host.ConfigMock.On("GetInt", "max_tracks_per_artist").Return(int64(3), true).Once()
	host.SubsonicAPIMock.On("Call", "getPlaylists.view?").
		Return(`{"subsonic-response":{"playlists":{"playlist":[]}}}`, nil).Times(2)
	host.ConfigMock.On("Get", "show_dates_in_title").Return("false", true)
	var createdURI string
	host.SubsonicAPIMock.On("Call", mock.MatchedBy(func(uri string) bool {
		if strings.HasPrefix(uri, "createPlaylist?") {
			createdURI = uri
			return true
		}
		return false
	})).Return(`{"subsonic-response":{}}`, nil).Once()

	err := rebuildCustomPlaylist(customPlaylistDef{Name: "Late", Genres: []string{"rock"}, Moods: []string{"energetic"}})

	require.NoError(t, err)
	require.Contains(t, createdURI, "songId=t9")
	require.Equal(t, 1, strings.Count(createdURI, "songId="))
}

func TestRebuildCustomPlaylist_GenreOnlyMatchesAnyListedGenre(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=genre%3Arock&count=2000&offset=0").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":3,"song":[{"id":"t1","title":"R","artist":"A"}]}}}`, nil).Once()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=genre%3Ametal&count=2000&offset=0").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":3,"song":[{"id":"t2","title":"M","artist":"B"}]}}}`, nil).Once()
	host.ConfigMock.On("GetInt", "playlist_size").Return(int64(50), true).Once()
	host.ConfigMock.On("GetInt", "max_tracks_per_artist").Return(int64(3), true).Once()
	host.SubsonicAPIMock.On("Call", "getPlaylists.view?").
		Return(`{"subsonic-response":{"playlists":{"playlist":[]}}}`, nil).Times(2)
	host.ConfigMock.On("Get", "show_dates_in_title").Return("false", true)
	var createdURI string
	host.SubsonicAPIMock.On("Call", mock.MatchedBy(func(uri string) bool {
		if strings.HasPrefix(uri, "createPlaylist?") {
			createdURI = uri
			return true
		}
		return false
	})).Return(`{"subsonic-response":{}}`, nil).Once()

	err := rebuildCustomPlaylist(customPlaylistDef{Name: "Rock Or Metal", Genres: []string{"rock", "metal"}})

	require.NoError(t, err)
	require.Contains(t, createdURI, "songId=t1")
	require.Contains(t, createdURI, "songId=t2")
}

func TestRebuildCustomPlaylist_SizeAndArtistCapOverridesWinOverGlobalDefaults(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Achill&count=2000&offset=0").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":3,"song":[
			{"id":"t1","title":"One","artist":"Same"},
			{"id":"t2","title":"Two","artist":"Same"},
			{"id":"t3","title":"Three","artist":"Other"}
		]}}}`, nil).Once()
	// The globals are still read (same as rebuildTagPlaylist always does),
	// but the per-playlist overrides below must be what actually gets used.
	host.ConfigMock.On("GetInt", "playlist_size").Return(int64(50), true).Once()
	host.ConfigMock.On("GetInt", "max_tracks_per_artist").Return(int64(3), true).Once()
	host.SubsonicAPIMock.On("Call", "getPlaylists.view?").
		Return(`{"subsonic-response":{"playlists":{"playlist":[]}}}`, nil).Times(2)
	host.ConfigMock.On("Get", "show_dates_in_title").Return("false", true)
	var createdURI string
	host.SubsonicAPIMock.On("Call", mock.MatchedBy(func(uri string) bool {
		if strings.HasPrefix(uri, "createPlaylist?") {
			createdURI = uri
			return true
		}
		return false
	})).Return(`{"subsonic-response":{}}`, nil).Once()

	err := rebuildCustomPlaylist(customPlaylistDef{
		Name: "Small Chill", Moods: []string{"chill"}, Size: 1, ArtistCap: 1, ArtistCapSet: true,
	})

	require.NoError(t, err)
	// size=1 overriding the global default of 50 means exactly one songId,
	// despite three matching tracks and an artist cap that would allow two
	// from "Same".
	require.Equal(t, 1, strings.Count(createdURI, "songId="))
}

func TestRebuildCustomPlaylist_NoMatchingTracksIsNotAnError(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=genre%3Arock&count=2000&offset=0").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":3,"song":[{"id":"t1","title":"R","artist":"A"}]}}}`, nil).Once()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Achill&count=2000&offset=0").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":0}}}`, nil).Once()

	err := rebuildCustomPlaylist(customPlaylistDef{Name: "Empty", Genres: []string{"rock"}, Moods: []string{"chill"}})

	require.NoError(t, err)
}

func TestStartRebuild_QueuesCustomPlaylistsAlongsideTagPlaylists(t *testing.T) {
	resetMocks()
	host.ConfigMock.ExpectedCalls, host.ConfigMock.Calls = nil, nil
	host.ConfigMock.On("Get", "navidrome_url").Return("", false).Maybe()
	host.ConfigMock.On("Get", "navidrome_user").Return("", false).Maybe()
	host.ConfigMock.On("Get", "navidrome_password").Return("", false).Maybe()
	host.ConfigMock.On("Get", "genre_allowlist").Return("", false).Maybe()
	host.ConfigMock.On("Get", "mood_allowlist").Return("", false).Maybe()

	host.SubsonicAPIMock.On("Call", "getAllUserTags.view?").
		Return(`{"subsonic-response":{"userTags":{"tag":[]}}}`, nil).Once()
	host.ConfigMock.On("Get", "playlist_tag_categories").Return("genre,mood", true).Once()
	host.ConfigMock.On("Get", "custom_playlists").
		Return("Workout Rock: genre=rock,metal | mood=energetic", true).Once()

	host.TaskMock.On("Enqueue", rebuildQueue, mock.MatchedBy(func(payload []byte) bool {
		var task rebuildTask
		if err := json.Unmarshal(payload, &task); err != nil {
			return false
		}
		return task.Name == "Workout Rock" &&
			strings.Join(task.Genres, ",") == "rock,metal" &&
			strings.Join(task.Moods, ",") == "energetic"
	})).Return("task-1", nil).Once()

	_, err := startRebuild()

	require.NoError(t, err)
	host.TaskMock.AssertExpectations(t)
}

func TestOnTaskExecute_DispatchesCustomPlaylistPayload(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=genre%3Arock&count=2000&offset=0").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":3,"song":[{"id":"t1","title":"T","artist":"A"}]}}}`, nil).Once()
	host.ConfigMock.On("GetInt", "playlist_size").Return(int64(50), true).Once()
	host.ConfigMock.On("GetInt", "max_tracks_per_artist").Return(int64(3), true).Once()
	host.SubsonicAPIMock.On("Call", "getPlaylists.view?").
		Return(`{"subsonic-response":{"playlists":{"playlist":[]}}}`, nil).Times(2)
	host.ConfigMock.On("Get", "show_dates_in_title").Return("false", true)
	host.SubsonicAPIMock.On("Call", mock.MatchedBy(func(uri string) bool {
		return strings.HasPrefix(uri, "createPlaylist?")
	})).Return(`{"subsonic-response":{}}`, nil).Once()

	payload, _ := json.Marshal(rebuildTask{Name: "Just Rock", Genres: []string{"rock"}, Size: 20})

	result, err := (&moodPlugin{}).OnTaskExecute(taskworker.TaskExecuteRequest{Payload: payload})

	require.NoError(t, err)
	require.Equal(t, "rebuilt custom playlist Just Rock", result)
}

func TestOnTaskExecute_EmptyPayloadErrors(t *testing.T) {
	resetMocks()

	payload, _ := json.Marshal(rebuildTask{})

	_, err := (&moodPlugin{}).OnTaskExecute(taskworker.TaskExecuteRequest{Payload: payload})

	require.Error(t, err)
}

// ── Rebuild pipeline ─────────────────────────────────────────────

func TestStartRebuild_FiltersToConfiguredCategoriesAndEnqueues(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getAllUserTags.view?").
		Return(`{"subsonic-response":{"userTags":{"tag":["genre:rock","mood:chill","language:english"]}}}`, nil).Once()
	host.ConfigMock.On("Get", "playlist_tag_categories").Return("genre,mood", true).Once()

	host.TaskMock.On("Enqueue", rebuildQueue, mock.MatchedBy(func(payload []byte) bool {
		var task map[string]string
		if err := json.Unmarshal(payload, &task); err != nil {
			return false
		}
		return task["tag"] == "genre:rock"
	})).Return("task-1", nil).Once()
	host.TaskMock.On("Enqueue", rebuildQueue, mock.MatchedBy(func(payload []byte) bool {
		var task map[string]string
		if err := json.Unmarshal(payload, &task); err != nil {
			return false
		}
		return task["tag"] == "mood:chill"
	})).Return("task-2", nil).Once()

	_, err := startRebuild()

	require.NoError(t, err)
	host.TaskMock.AssertExpectations(t)
	host.TaskMock.AssertNotCalled(t, "Enqueue", rebuildQueue, mock.MatchedBy(func(payload []byte) bool {
		var task map[string]string
		json.Unmarshal(payload, &task)
		return task["tag"] == "language:english"
	}))
}

func TestStartRebuild_GenreAllowlistOnlyNarrowsGenres(t *testing.T) {
	resetMocks()
	host.ConfigMock.ExpectedCalls, host.ConfigMock.Calls = nil, nil // drop the blanket "unset" defaults below
	host.ConfigMock.On("Get", "navidrome_url").Return("", false).Maybe()
	host.ConfigMock.On("Get", "navidrome_user").Return("", false).Maybe()
	host.ConfigMock.On("Get", "navidrome_password").Return("", false).Maybe()
	host.ConfigMock.On("Get", "mood_allowlist").Return("", false).Maybe()
	host.ConfigMock.On("Get", "custom_playlists").Return("", false).Maybe()

	host.SubsonicAPIMock.On("Call", "getAllUserTags.view?").
		Return(`{"subsonic-response":{"userTags":{"tag":["genre:rock","genre:electronic","mood:chill"]}}}`, nil).Once()
	host.ConfigMock.On("Get", "playlist_tag_categories").Return("genre,mood", true).Once()
	host.ConfigMock.On("Get", "genre_allowlist").Return("rock", true).Once()

	host.TaskMock.On("Enqueue", rebuildQueue, mock.MatchedBy(func(payload []byte) bool {
		var task map[string]string
		json.Unmarshal(payload, &task)
		return task["tag"] == "genre:rock"
	})).Return("task-1", nil).Once()
	// mood_allowlist is unset, so mood:chill is unaffected by the genre allowlist.
	host.TaskMock.On("Enqueue", rebuildQueue, mock.MatchedBy(func(payload []byte) bool {
		var task map[string]string
		json.Unmarshal(payload, &task)
		return task["tag"] == "mood:chill"
	})).Return("task-2", nil).Once()

	_, err := startRebuild()

	require.NoError(t, err)
	host.TaskMock.AssertExpectations(t)
	host.TaskMock.AssertNotCalled(t, "Enqueue", rebuildQueue, mock.MatchedBy(func(payload []byte) bool {
		var task map[string]string
		json.Unmarshal(payload, &task)
		return task["tag"] == "genre:electronic"
	}))
}

func TestStartRebuild_ExplicitlyEmptyAllowlistBuildsNothingForThatCategory(t *testing.T) {
	resetMocks()
	host.ConfigMock.ExpectedCalls, host.ConfigMock.Calls = nil, nil // drop the blanket "unset" defaults below
	host.ConfigMock.On("Get", "navidrome_url").Return("", false).Maybe()
	host.ConfigMock.On("Get", "navidrome_user").Return("", false).Maybe()
	host.ConfigMock.On("Get", "navidrome_password").Return("", false).Maybe()
	host.ConfigMock.On("Get", "genre_allowlist").Return("", true).Once() // present but cleared
	host.ConfigMock.On("Get", "custom_playlists").Return("", false).Maybe()

	host.SubsonicAPIMock.On("Call", "getAllUserTags.view?").
		Return(`{"subsonic-response":{"userTags":{"tag":["genre:rock","mood:chill"]}}}`, nil).Once()
	host.ConfigMock.On("Get", "playlist_tag_categories").Return("genre,mood", true).Once()
	host.ConfigMock.On("Get", "mood_allowlist").Return("", false).Once() // never configured - falls back to default (allow all)

	host.TaskMock.On("Enqueue", rebuildQueue, mock.MatchedBy(func(payload []byte) bool {
		var task map[string]string
		json.Unmarshal(payload, &task)
		return task["tag"] == "mood:chill"
	})).Return("task-1", nil).Once()

	_, err := startRebuild()

	require.NoError(t, err)
	host.TaskMock.AssertExpectations(t)
	host.TaskMock.AssertNotCalled(t, "Enqueue", rebuildQueue, mock.MatchedBy(func(payload []byte) bool {
		var task map[string]string
		json.Unmarshal(payload, &task)
		return task["tag"] == "genre:rock"
	}))
}

func TestRebuildTagPlaylist_SelectsAndUpsertsPlaylist(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Achill&count=600&random=true").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":3,"song":[
			{"id":"t1","title":"Song One","artist":"Artist A"},
			{"id":"t2","title":"Song Two","artist":"Artist B"}
		]}}}`, nil).Once()
	host.ConfigMock.On("GetInt", "playlist_size").Return(int64(50), true).Once()
	host.ConfigMock.On("GetInt", "max_tracks_per_artist").Return(int64(3), true).Once()
	host.SubsonicAPIMock.On("Call", "getPlaylists.view?").
		Return(`{"subsonic-response":{"playlists":{"playlist":[]}}}`, nil).Times(2)
	host.ConfigMock.On("Get", "show_dates_in_title").Return("false", true)
	host.SubsonicAPIMock.On("Call", mock.MatchedBy(func(uri string) bool {
		return strings.HasPrefix(uri, "createPlaylist?")
	})).Return(`{"subsonic-response":{}}`, nil).Once()

	err := rebuildTagPlaylist("mood:chill")

	require.NoError(t, err)
	host.SubsonicAPIMock.AssertExpectations(t)
}

func TestRebuildTagPlaylist_NoTracksIsNotAnError(t *testing.T) {
	resetMocks()
	host.ConfigMock.On("GetInt", "playlist_size").Return(int64(50), true).Once()
	host.ConfigMock.On("GetInt", "max_tracks_per_artist").Return(int64(3), true).Once()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Aobscure&count=600&random=true").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":0}}}`, nil).Once()

	err := rebuildTagPlaylist("mood:obscure")

	require.NoError(t, err)
}

func TestOnTaskExecute_ParsesPayloadAndRebuilds(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=genre%3Arock&count=600&random=true").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":3,"song":[{"id":"t1","title":"T","artist":"A"}]}}}`, nil).Once()
	host.ConfigMock.On("GetInt", "playlist_size").Return(int64(50), true)
	host.ConfigMock.On("GetInt", "max_tracks_per_artist").Return(int64(3), true)
	host.SubsonicAPIMock.On("Call", "getPlaylists.view?").
		Return(`{"subsonic-response":{"playlists":{"playlist":[]}}}`, nil)
	host.ConfigMock.On("Get", "show_dates_in_title").Return("false", true)
	host.SubsonicAPIMock.On("Call", mock.MatchedBy(func(uri string) bool {
		return strings.HasPrefix(uri, "createPlaylist")
	})).Return(`{"subsonic-response":{}}`, nil)

	payload, _ := json.Marshal(map[string]string{"tag": "genre:rock"})

	result, err := (&moodPlugin{}).OnTaskExecute(taskworker.TaskExecuteRequest{
		QueueName: rebuildQueue,
		TaskID:    "task-1",
		Payload:   payload,
		Attempt:   1,
	})

	require.NoError(t, err)
	require.Equal(t, "rebuilt genre:rock", result)
}

func TestOnTaskExecute_InvalidPayloadErrors(t *testing.T) {
	resetMocks()

	_, err := (&moodPlugin{}).OnTaskExecute(taskworker.TaskExecuteRequest{Payload: []byte("not json")})

	require.Error(t, err)
}

// ── Instant Mix ──────────────────────────────────────────────────

func TestGetSimilarSongsByTrack_RanksByTagOverlap(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getUserTags.view?id=source").
		Return(`{"subsonic-response":{"userTags":{"tag":["genre:rock","mood:energetic"]}}}`, nil).Once()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=genre%3Arock&count=2000&offset=0").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":3,"song":[
			{"id":"source","title":"Source Track","artist":"Me"},
			{"id":"t1","title":"Only Genre Match","artist":"A"},
			{"id":"t2","title":"Both Match","artist":"B"}
		]}}}`, nil).Once()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=mood%3Aenergetic&count=2000&offset=0").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":3,"song":[
			{"id":"t2","title":"Both Match","artist":"B"}
		]}}}`, nil).Once()

	p := &moodPlugin{}
	resp, err := p.GetSimilarSongsByTrack(metadata.SimilarSongsByTrackRequest{ID: "source", Count: 5})

	require.NoError(t, err)
	require.Len(t, resp.Songs, 2)
	require.Equal(t, "t2", resp.Songs[0].ID) // higher overlap (2 tags) ranks first
	require.Equal(t, "t1", resp.Songs[1].ID)
}

func TestGetSimilarSongsByTrack_NoTagsReturnsEmpty(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getUserTags.view?id=untagged").
		Return(`{"subsonic-response":{"userTags":{"tag":[]}}}`, nil).Once()

	p := &moodPlugin{}
	resp, err := p.GetSimilarSongsByTrack(metadata.SimilarSongsByTrackRequest{ID: "untagged", Count: 5})

	require.NoError(t, err)
	require.Empty(t, resp.Songs)
}

// ── Lifecycle / scheduling ───────────────────────────────────────

func TestOnInit_SchedulesRebuildAndCreatesQueue(t *testing.T) {
	resetMocks()
	host.ConfigMock.On("Get", "rebuild_schedule").Return("0 * * * *", true).Once()
	host.SchedulerMock.On("ScheduleRecurring", "0 * * * *", rebuildPayload, "mood-rebuild-schedule").
		Return("mood-rebuild-schedule", nil).Once()
	host.ConfigMock.On("Get", "enrich_playlists").Return("false", true).Once()
	host.TaskMock.On("ClearQueue", rebuildQueue).Return(int64(0), nil).Once()
	host.ConfigMock.On("GetInt", "max_concurrency").Return(int64(2), true).Once()
	host.TaskMock.On("CreateQueue", rebuildQueue, host.QueueConfig{
		Concurrency: 2, MaxRetries: 3, BackoffMs: 10_000,
	}).Return(nil).Once()

	err := (&moodPlugin{}).OnInit()

	require.NoError(t, err)
	host.SchedulerMock.AssertExpectations(t)
	host.TaskMock.AssertExpectations(t)
}

func TestOnInit_PropagatesScheduleError(t *testing.T) {
	resetMocks()
	host.ConfigMock.On("Get", "rebuild_schedule").Return("", false).Once()
	host.SchedulerMock.On("ScheduleRecurring", "0 * * * *", rebuildPayload, "mood-rebuild-schedule").
		Return("", errors.New("scheduler unavailable")).Once()

	err := (&moodPlugin{}).OnInit()

	require.Error(t, err)
}

func TestOnCallback_DispatchesRebuild(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getAllUserTags.view?").
		Return(`{"subsonic-response":{"userTags":{"tag":[]}}}`, nil).Once()
	host.ConfigMock.On("Get", "playlist_tag_categories").Return("genre,mood", true).Once()

	err := (&moodPlugin{}).OnCallback(scheduler.SchedulerCallbackRequest{Payload: rebuildPayload})

	require.NoError(t, err)
}

func TestOnCallback_UnknownPayloadIsHarmless(t *testing.T) {
	resetMocks()

	err := (&moodPlugin{}).OnCallback(scheduler.SchedulerCallbackRequest{Payload: "something-unexpected"})

	require.NoError(t, err)
}

// ── Playlist groups ──────────────────────────────────────────────

func captureCreate(t *testing.T) *string {
	t.Helper()
	var uri string
	host.ConfigMock.On("Get", "show_dates_in_title").Return("false", true)
	host.SubsonicAPIMock.On("Call", mock.MatchedBy(func(u string) bool {
		if strings.HasPrefix(u, "createPlaylist?") {
			uri = u
			return true
		}
		return false
	})).Return(`{"subsonic-response":{}}`, nil)
	host.SubsonicAPIMock.On("Call", mock.MatchedBy(func(u string) bool { return strings.HasPrefix(u, "updatePlaylist?") })).
		Return(`{"subsonic-response":{}}`, nil).Maybe()
	return &uri
}

func TestUpsertPlaylist_NewPlaylistIsFiledInTheGroup(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getPlaylists.view?").Return(`{"subsonic-response":{"playlists":{"playlist":[]}}}`, nil)
	uri := captureCreate(t)

	upsertPlaylist("AI Chill Mix", []string{"t1"}, map[string]string{}, "AI Moods")

	require.Contains(t, *uri, "name=AI+Chill+Mix")
	require.Contains(t, *uri, "group=AI+Moods")
}

func TestUpsertPlaylist_ExistingPlaylistIsReplacedWithoutTouchingItsGroup(t *testing.T) {
	resetMocks()
	var calls []string
	host.ConfigMock.On("Get", "show_dates_in_title").Return("false", true)
	host.SubsonicAPIMock.On("Call", mock.MatchedBy(func(u string) bool {
		calls = append(calls, u)
		return strings.HasPrefix(u, "createPlaylist?") || strings.HasPrefix(u, "updatePlaylist?")
	})).Return(`{"subsonic-response":{}}`, nil)

	// The user moved "AI Chill Mix" into their own group; the rebuild finds it by name.
	upsertPlaylist("AI Chill Mix", []string{"t1"}, map[string]string{"AI Chill Mix": "p1"}, "AI Moods")

	require.NotEmpty(t, calls)
	for _, c := range calls {
		require.NotContains(t, c, "group=")
		require.Contains(t, c, "playlistId=p1")
	}
}

func TestUpsertPlaylist_NoGroupWhenEmpty(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getPlaylists.view?").Return(`{"subsonic-response":{"playlists":{"playlist":[]}}}`, nil)
	uri := captureCreate(t)

	upsertPlaylist("AI Chill Mix", []string{"t1"}, map[string]string{}, "")

	require.NotContains(t, *uri, "group=")
}

func TestGroupForTag_UsesTheSettingPerCategory(t *testing.T) {
	resetMocks()
	host.ConfigMock.ExpectedCalls = nil
	host.ConfigMock.On("Get", "playlist_group_moods").Return("Feelings", true)
	host.ConfigMock.On("Get", "playlist_group_genres").Return("none", true)
	host.ConfigMock.On("Get", "playlist_group_other").Return("", false)

	require.Equal(t, "Feelings", groupForTag("mood:chill"))
	require.Equal(t, "", groupForTag("genre:rock"), "none means no group")
	require.Equal(t, "AI Playlists", groupForTag("era:90s"), "a blank setting restores the default")
}

func TestGroupForTag_Defaults(t *testing.T) {
	resetMocks()
	require.Equal(t, "AI Moods", groupForTag("mood:chill"))
	require.Equal(t, "AI Genres", groupForTag("genre:rock"))
	require.Equal(t, "AI Playlists", groupForTag("energy:high"))
}

func TestRebuildCustomPlaylist_NewPlaylistGoesInTheOtherGroup(t *testing.T) {
	resetMocks()
	host.SubsonicAPIMock.On("Call", "getSongsByUserTag.view?tag=genre%3Arock&count=2000&offset=0").
		Return(`{"subsonic-response":{"songsByUserTag":{"totalCount":1,"song":[{"id":"t1","title":"R","artist":"A"}]}}}`, nil).Once()
	host.ConfigMock.On("GetInt", "playlist_size").Return(int64(50), true).Once()
	host.ConfigMock.On("GetInt", "max_tracks_per_artist").Return(int64(3), true).Once()
	host.SubsonicAPIMock.On("Call", "getPlaylists.view?").Return(`{"subsonic-response":{"playlists":{"playlist":[]}}}`, nil)
	uri := captureCreate(t)

	require.NoError(t, rebuildCustomPlaylist(customPlaylistDef{Name: "Rock Only", Genres: []string{"rock"}}))
	require.Contains(t, *uri, "group=AI+Playlists")
}

// ── Finding the existing playlist ────────────────────────────────

func TestFindPlaylistID_DoesNotClaimALongerName(t *testing.T) {
	existing := map[string]string{
		"Custom Folk Metal (21 Dec, 22:00)": "metal",
		"Custom Pop Rock":                   "poprock",
	}
	require.Equal(t, "", findPlaylistID(existing, "Custom Folk"))
	require.Equal(t, "", findPlaylistID(existing, "Custom Pop"))
	require.Equal(t, "metal", findPlaylistID(existing, "Custom Folk Metal"))
	require.Equal(t, "poprock", findPlaylistID(existing, "Custom Pop Rock"))
}

func TestFindPlaylistID_PicksTheLatestOfSeveral(t *testing.T) {
	existing := map[string]string{
		"Custom Folk":                       "undated",
		"Custom Folk (30 Nov, 23:00)":       "november",
		"Custom Folk (21 Dec, 09:00)":       "morning",
		"Custom Folk (21 Dec, 22:00)":       "latest",
		"Custom Folk Metal (21 Dec, 23:00)": "metal",
	}
	for range 50 { // map order is random
		require.Equal(t, "latest", findPlaylistID(existing, "Custom Folk"))
	}
}

// Rebuilds Folk and Folk Metal every hour for a day against a fake server.
func TestUpsertPlaylist_OverlappingNamesDoNotPileUp(t *testing.T) {
	resetMocks()
	host.ConfigMock.On("Get", "show_dates_in_title").Return("true", true)
	names := map[string]string{} // id -> name
	byName := func() map[string]string {
		m := map[string]string{}
		for id, n := range names {
			m[n] = id
		}
		return m
	}
	host.SubsonicAPIMock.On("Call", "getPlaylists.view?").Return(`{"subsonic-response":{"playlists":{"playlist":[]}}}`, nil)
	host.SubsonicAPIMock.On("Call", mock.Anything).Return(`{"subsonic-response":{}}`, nil).Run(func(args mock.Arguments) {
		endpoint, query, _ := strings.Cut(args.String(0), "?")
		q, err := url.ParseQuery(query)
		require.NoError(t, err)
		if id := q.Get("playlistId"); id == "" {
			names[fmt.Sprintf("p%d", len(names)+1)] = q.Get("name")
		} else if endpoint == "updatePlaylist" {
			names[id] = q.Get("name")
		}
	})

	for range 24 {
		upsertPlaylist("Custom Folk Metal", []string{"m"}, byName(), "")
		upsertPlaylist("Custom Folk", []string{"f"}, byName(), "")
	}

	require.Len(t, names, 2)
}
