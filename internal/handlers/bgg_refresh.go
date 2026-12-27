package handlers

import (
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/christian-klein/bgtags/internal/bgg"
	"github.com/christian-klein/bgtags/internal/database"
)

// bggRefreshJob tracks the admin "refresh player counts from BGG" run.
// Only one run happens at a time; its progress is kept in memory.
type bggRefreshJob struct {
	mu       sync.Mutex
	running  bool
	total    int
	checked  int
	updated  int
	missing  int
	failed   int
	lastErr  string
	started  time.Time
	finished time.Time
}

type bggRefreshStatus struct {
	Running                                  bool
	Total, Checked, Updated, Missing, Failed int
	LastErr                                  string
	Started, Finished                        time.Time
}

func (j *bggRefreshJob) snapshot() bggRefreshStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	return bggRefreshStatus{
		Running: j.running, Total: j.total, Checked: j.checked, Updated: j.updated,
		Missing: j.missing, Failed: j.failed, LastErr: j.lastErr,
		Started: j.started, Finished: j.finished,
	}
}

// bggRefreshPause is the wait between BGG requests. BGG throttles clients
// that ask too fast, so keep it a few seconds in production.
const bggRefreshPause = 5 * time.Second

// HandleAdminBGGRefresh starts a refresh (POST) or reports its progress (GET).
func (h *Handler) HandleAdminBGGRefresh(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		h.startBGGRefresh()
	case http.MethodGet:
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	writeBGGRefreshStatus(w, h.bggRefresh.snapshot())
}

// startBGGRefresh launches the background refresh unless one is running.
func (h *Handler) startBGGRefresh() {
	j := &h.bggRefresh
	j.mu.Lock()
	if j.running {
		j.mu.Unlock()
		return
	}
	j.running, j.started, j.finished = true, time.Now(), time.Time{}
	j.total, j.checked, j.updated, j.missing, j.failed, j.lastErr = 0, 0, 0, 0, 0, ""
	j.mu.Unlock()

	client := bgg.NewClient(h.getBGGToken())
	if h.bggBaseURL != "" {
		client.BaseURL = h.bggBaseURL
	}
	pause := bggRefreshPause
	if h.bggPause != nil {
		pause = *h.bggPause
	}

	go func() {
		err := h.runBGGRefresh(client, pause)
		j.mu.Lock()
		defer j.mu.Unlock()
		if err != nil {
			j.lastErr = err.Error()
		}
		j.running = false
		j.finished = time.Now()
		log.Printf("[bgtags] BGG player count refresh done: %d checked, %d updated, %d not on BGG, %d failed",
			j.checked, j.updated, j.missing, j.failed)
	}()
}

// runBGGRefresh asks BGG for every game that has a BGG id, in batches, and
// writes back BGG's min/max/best player counts where they differ.
func (h *Handler) runBGGRefresh(client *bgg.Client, pause time.Duration) error {
	games, err := h.db.ListGames("", 0)
	if err != nil {
		return fmt.Errorf("listing games: %w", err)
	}

	byBGG := make(map[int][]database.Game)
	var ids []int
	for _, g := range games {
		id := 0
		if g.BggID != nil && *g.BggID > 0 {
			id = *g.BggID
		} else if parsed, ok := bgg.ExtractBggIDFromURL(g.BggURL); ok {
			id = parsed
		}
		if id == 0 {
			continue
		}
		if _, seen := byBGG[id]; !seen {
			ids = append(ids, id)
		}
		byBGG[id] = append(byBGG[id], g)
	}

	j := &h.bggRefresh
	j.mu.Lock()
	j.total = len(ids)
	j.mu.Unlock()

	for start := 0; start < len(ids); start += bgg.MaxThingIDs {
		end := start + bgg.MaxThingIDs
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		if start > 0 {
			time.Sleep(pause)
		}

		details, err := fetchWithRetry(client, batch, pause)
		if err != nil {
			log.Printf("[bgtags] BGG refresh batch failed: %v", err)
			j.mu.Lock()
			j.checked += len(batch)
			j.failed += len(batch)
			j.lastErr = err.Error()
			j.mu.Unlock()
			continue
		}

		var updated, missing, failed int
		for _, id := range batch {
			d, ok := details[id]
			if !ok || d.MinPlayers <= 0 || d.MaxPlayers <= 0 {
				missing++
				continue
			}
			minP, maxP := d.MinPlayers, d.MaxPlayers
			if maxP < minP {
				maxP = minP
			}
			for _, g := range byBGG[id] {
				changed, err := h.db.UpdatePlayerCounts(g.ID, minP, maxP, d.BestPlayers)
				if err != nil {
					log.Printf("[bgtags] BGG refresh: updating game %d: %v", g.ID, err)
					failed++
					continue
				}
				if changed {
					log.Printf("[bgtags] BGG refresh: %s players %d-%d (best %q) -> %d-%d (best %q)",
						g.Name, g.MinPlayers, g.MaxPlayers, g.BestPlayers, minP, maxP, d.BestPlayers)
					updated++
				}
			}
		}

		j.mu.Lock()
		j.checked += len(batch)
		j.updated += updated
		j.missing += missing
		j.failed += failed
		j.mu.Unlock()
	}
	return nil
}

// fetchWithRetry retries a batch a few times when BGG says to slow down
// (429) or that the request is queued (202).
func fetchWithRetry(client *bgg.Client, ids []int, pause time.Duration) (map[int]*bgg.GameDetails, error) {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(pause * time.Duration(attempt*3))
		}
		details, err := client.GetThingsDetails(ids)
		if err == nil {
			return details, nil
		}
		lastErr = err
		var se *bgg.StatusError
		if !errors.As(err, &se) || (se.Code != http.StatusTooManyRequests && se.Code != http.StatusAccepted && se.Code < 500) {
			return nil, err
		}
	}
	return nil, lastErr
}

func writeBGGRefreshStatus(w http.ResponseWriter, s bggRefreshStatus) {
	if s.Running {
		fmt.Fprintf(w, `<div id="bgg-refresh-status" hx-get="/admin/bgg-refresh" hx-trigger="every 3s" hx-swap="outerHTML" style="font-size: 0.9rem; color: var(--text-secondary);">
	<span class="spinner-icon" style="width: 0.85rem; height: 0.85rem;"></span>
	Checking BoardGameGeek: %d of %d games so far, %d updated.
</div>`, s.Checked, s.Total, s.Updated)
		return
	}
	if s.Started.IsZero() {
		fmt.Fprint(w, `<div id="bgg-refresh-status"></div>`)
		return
	}
	msg := fmt.Sprintf("✓ Done: checked %d games, updated %d.", s.Checked, s.Updated)
	if s.Missing > 0 {
		msg += fmt.Sprintf(" %d had no player counts on BGG.", s.Missing)
	}
	if s.Failed > 0 {
		msg += fmt.Sprintf(" %d could not be checked.", s.Failed)
	}
	color := "#34d399"
	if s.LastErr != "" {
		color = "#fbbf24"
		msg += " Last error: " + s.LastErr
	}
	fmt.Fprintf(w, `<div id="bgg-refresh-status" style="font-size: 0.9rem; color: %s;">%s</div>`, color, html.EscapeString(msg))
}
