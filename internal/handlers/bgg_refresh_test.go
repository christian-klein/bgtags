package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/christian-klein/bgtags/internal/database"
)

func TestAdminBGGRefreshUpdatesPlayerCounts(t *testing.T) {
	h, db, _ := setupTestHandler(t)
	defer db.Close()

	// 7 Wonders Duel stored with wrong counts; BGG says 2-2, best 2.
	duel := &database.Game{Name: "7 Wonders Duel", URL: "duel.pdf", MinPlayers: 1, MaxPlayers: 6,
		BggURL: "https://boardgamegeek.com/boardgame/173346/7-wonders-duel"}
	// Already correct: should not count as updated.
	tm := &database.Game{Name: "Terraforming Mars", URL: "tm.pdf", MinPlayers: 1, MaxPlayers: 5, BestPlayers: "3",
		BggURL: "https://boardgamegeek.com/boardgame/167791/terraforming-mars"}
	// No BGG link: skipped.
	local := &database.Game{Name: "House Rules", URL: "house.pdf", MinPlayers: 1, MaxPlayers: 4}
	for _, g := range []*database.Game{duel, tm, local} {
		if err := db.CreateGame(g); err != nil {
			t.Fatalf("create %s: %v", g.Name, err)
		}
	}

	var gotIDs string
	bggServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIDs = r.URL.Query().Get("id")
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<items>
<item type="boardgame" id="173346"><name type="primary" value="7 Wonders Duel"/>
 <minplayers value="2"/><maxplayers value="2"/>
 <poll name="suggested_numplayers" totalvotes="10"><results numplayers="2"><result value="Best" numvotes="10"/></results></poll>
</item>
<item type="boardgame" id="167791"><name type="primary" value="Terraforming Mars"/>
 <minplayers value="1"/><maxplayers value="5"/>
 <poll name="suggested_numplayers" totalvotes="10"><results numplayers="3"><result value="Best" numvotes="10"/></results></poll>
</item>
</items>`)
	}))
	defer bggServer.Close()
	h.bggBaseURL = bggServer.URL
	noPause := time.Duration(0)
	h.bggPause = &noPause

	rec := httptest.NewRecorder()
	h.HandleAdminBGGRefresh(rec, httptest.NewRequest("POST", "/admin/bgg-refresh", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}

	deadline := time.Now().Add(5 * time.Second)
	for h.bggRefresh.snapshot().Running {
		if time.Now().After(deadline) {
			t.Fatal("refresh did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if !strings.Contains(gotIDs, "173346") || !strings.Contains(gotIDs, "167791") {
		t.Errorf("expected both BGG ids in one request, got %q", gotIDs)
	}

	got, _ := db.GetGame(duel.ID)
	if got.MinPlayers != 2 || got.MaxPlayers != 2 || got.BestPlayers != "2" {
		t.Errorf("7 Wonders Duel: expected 2-2 best 2, got %d-%d best %q", got.MinPlayers, got.MaxPlayers, got.BestPlayers)
	}
	got, _ = db.GetGame(local.ID)
	if got.MinPlayers != 1 || got.MaxPlayers != 4 {
		t.Errorf("game without BGG link should be untouched, got %d-%d", got.MinPlayers, got.MaxPlayers)
	}

	s := h.bggRefresh.snapshot()
	if s.Total != 2 || s.Checked != 2 || s.Updated != 1 || s.Failed != 0 {
		t.Errorf("unexpected status: %+v", s)
	}

	rec = httptest.NewRecorder()
	h.HandleAdminBGGRefresh(rec, httptest.NewRequest("GET", "/admin/bgg-refresh", nil))
	if !strings.Contains(rec.Body.String(), "checked 2 games, updated 1") {
		t.Errorf("status fragment missing summary: %s", rec.Body.String())
	}
}

func TestFormatPlayerRange(t *testing.T) {
	cases := map[[2]int]string{
		{1, 1}: "1 Player",
		{2, 2}: "2 Players",
		{1, 4}: "1-4 Players",
		{3, 2}: "3 Players",
	}
	for in, want := range cases {
		if got := formatPlayerRange(in[0], in[1]); got != want {
			t.Errorf("formatPlayerRange(%d, %d) = %q, want %q", in[0], in[1], got, want)
		}
	}
}
