package handlers

import (
	"fmt"
	"html/template"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"context"

	"github.com/christian-klein/bgtags/internal/auth"
	"github.com/christian-klein/bgtags/internal/backup"
	"github.com/christian-klein/bgtags/internal/config"
	"github.com/christian-klein/bgtags/internal/database"
	"github.com/christian-klein/bgtags/internal/middleware"
)

type Handler struct {
	db       *database.DB
	cfg      *config.Config
	pages    map[string]*template.Template
	partials *template.Template
	oidc     *auth.OIDCService

	// bggRefresh tracks the admin "refresh player counts from BGG" job.
	bggRefresh bggRefreshJob
	// bggBaseURL and bggPause override the BGG endpoint and the wait
	// between requests (tests only).
	bggBaseURL string
	bggPause   *time.Duration
	oidcMu     sync.Mutex
}

type PageData struct {
	Title           string
	Games           []GameView
	Game            *GameView
	ParentGame      *database.Game
	Documents       []database.GameDocument
	Expansions      []database.Game
	TotalCount      int
	TotalGames      int
	TotalExpansions int
	SearchQuery     string
	PlayerCount     int
	MinComplexity   float64
	MaxComplexity   float64
	SortBy          string
	SortOrder       string
	BaseURL         string
	ActiveNav       string
	Backups         []*backup.BackupFileMeta
	Message         string
	Error           string

	// Sections for quick jump rail and in-grid grouping
	Sections      []QuickJumpSection
	SectionGroups []SectionGroup

	// PDF Optimization
	OptTotal      int
	OptLinearized int
	OptPending    int

	// Settings
	Settings        database.AdminSettings
	APITokenFromEnv bool

	// Collections
	AvailableCollections  []database.CollectionOption
	CollectionDisplayName string
	SelectedCollection    string
	CanManageCollection   bool
	CurrentCollectionUser string
	LocalDevMode          bool
	DevUser               string

	// Expansion Files
	ExpansionFiles []ExpansionFilesView

	// Auth & RBAC
	OIDCEnabled     bool
	IsAuthenticated bool
	IsAdmin         bool
	User            *auth.SessionData

	// BGListsURL is the header link to bglists; empty hides it.
	BGListsURL string
}

type ExpansionFilesView struct {
	Expansion   database.Game
	DisplayName string
	Documents   []database.GameDocument
}

type GameView struct {
	database.Game
	RulesHubURL     string
	QRCodeURL       string
	PrimaryRulesURL string
	Documents       []database.GameDocument
	Expansions      []database.Game
	ParentGame      *database.Game
	SharedCount     int
	SharedUsers     []string
}

type QuickJumpSection struct {
	Key   string
	Label string
	Title string
	Count int
}

type SectionGroup struct {
	Section QuickJumpSection
	Games   []GameView
}

func New(db *database.DB, cfg *config.Config, tmplDir string) (*Handler, error) {
	funcMap := template.FuncMap{
		"formatSize":  backup.FormatFileSize,
		"playerRange": formatPlayerRange,
		"formatDate": func(t interface{}) string {
			if tm, ok := t.(database.Game); ok {
				return tm.CreatedAt.Format("Jan 02, 2006")
			}
			return ""
		},
	}

	layoutPath := filepath.Join(tmplDir, "layout.html")
	partialFiles, err := filepath.Glob(filepath.Join(tmplDir, "partials", "*.html"))
	if err != nil {
		return nil, fmt.Errorf("listing partial templates: %w", err)
	}

	pages := make(map[string]*template.Template)
	for _, pageName := range []string{"index.html", "stickers.html", "rules_hub.html", "admin.html", "collection.html"} {
		pagePath := filepath.Join(tmplDir, pageName)
		files := append([]string{layoutPath, pagePath}, partialFiles...)
		t, err := template.New("layout.html").Funcs(funcMap).ParseFiles(files...)
		if err != nil {
			return nil, fmt.Errorf("parsing page template %s: %w", pageName, err)
		}
		pages[pageName] = t
	}

	partialsTmpl, err := template.New("").Funcs(funcMap).ParseFiles(partialFiles...)
	if err != nil {
		return nil, fmt.Errorf("parsing partial templates: %w", err)
	}

	oidc, err := auth.NewOIDCService(context.Background(), cfg.OIDCIssuerURL, cfg.OIDCClientID, cfg.OIDCClientSecret, cfg.OIDCRedirectURL, cfg.OIDCEnabled)
	if err != nil {
		log.Printf("[bgtags] Warning: failed to initialize OIDC provider: %v", err)
	}

	return &Handler{
		db:       db,
		cfg:      cfg,
		pages:    pages,
		partials: partialsTmpl,
		oidc:     oidc,
	}, nil
}

// formatPlayerRange renders a player count for badges: "2 Players" when min
// and max match, "1 Player" for solo-only games, otherwise "1-4 Players".
func formatPlayerRange(minPlayers, maxPlayers int) string {
	if maxPlayers < minPlayers {
		maxPlayers = minPlayers
	}
	if minPlayers == maxPlayers {
		if minPlayers == 1 {
			return "1 Player"
		}
		return fmt.Sprintf("%d Players", minPlayers)
	}
	return fmt.Sprintf("%d-%d Players", minPlayers, maxPlayers)
}

// oidcService returns a ready OIDC service, retrying provider discovery if it
// failed at startup (e.g. the identity provider was not reachable yet).
// Returns nil when OIDC is disabled or still unavailable.
func (h *Handler) oidcService() *auth.OIDCService {
	if !h.cfg.OIDCEnabled {
		return nil
	}
	h.oidcMu.Lock()
	defer h.oidcMu.Unlock()
	if h.oidc.IsEnabled() {
		return h.oidc
	}
	svc, err := auth.NewOIDCService(context.Background(), h.cfg.OIDCIssuerURL, h.cfg.OIDCClientID, h.cfg.OIDCClientSecret, h.cfg.OIDCRedirectURL, h.cfg.OIDCEnabled)
	if err != nil {
		log.Printf("[bgtags] OIDC provider still unavailable: %v", err)
		return nil
	}
	h.oidc = svc
	if !svc.IsEnabled() {
		return nil
	}
	return svc
}

func (h *Handler) getBaseURL(r *http.Request) string {
	if h.cfg.BaseURL != "" {
		return strings.TrimRight(h.cfg.BaseURL, "/")
	}
	proto := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		proto = "https"
	}
	host := r.Host
	if fwdHost := r.Header.Get("X-Forwarded-Host"); fwdHost != "" {
		host = fwdHost
	}
	return fmt.Sprintf("%s://%s", proto, host)
}

func (h *Handler) toGameViews(games []database.Game, baseURL string) []GameView {
	views := make([]GameView, len(games))
	for i, g := range games {
		rulesHubURL := fmt.Sprintf("%s/games/%d/rules", baseURL, g.ID)
		qrURL := fmt.Sprintf("/qr?url=%s", rulesHubURL)
		primaryURL := fmt.Sprintf("%s/rules/%s", baseURL, g.URL)
		views[i] = GameView{
			Game:            g,
			RulesHubURL:     rulesHubURL,
			QRCodeURL:       qrURL,
			PrimaryRulesURL: primaryURL,
		}
	}
	return views
}

func buildQuickJumpSections(games []GameView, sortBy, sortOrder string) ([]QuickJumpSection, []SectionGroup) {
	if len(games) == 0 {
		return nil, nil
	}

	getSectionInfo := func(g *GameView) (key, label, title string) {
		switch sortBy {
		case "rating":
			if g.Rating >= 8.0 {
				return "sec-rate-8", "8+", "⭐ 8.0 – 10.0 Rating"
			} else if g.Rating >= 7.0 {
				return "sec-rate-7", "7+", "⭐ 7.0 – 7.9 Rating"
			} else if g.Rating >= 6.0 {
				return "sec-rate-6", "6+", "⭐ 6.0 – 6.9 Rating"
			} else if g.Rating > 0.0 {
				return "sec-rate-sub6", "<6", "⭐ Under 6.0 Rating"
			}
			return "sec-rate-nr", "NR", "⭐ Not Rated"

		case "complexity":
			if g.Complexity >= 4.0 {
				return "sec-comp-4", "4+", "🧠 4.0 – 5.0 (Heavy)"
			} else if g.Complexity >= 3.0 {
				return "sec-comp-3", "3+", "🧠 3.0 – 3.9 (Medium-Heavy)"
			} else if g.Complexity >= 2.0 {
				return "sec-comp-2", "2+", "🧠 2.0 – 2.9 (Medium)"
			} else if g.Complexity >= 1.0 {
				return "sec-comp-1", "1+", "🧠 1.0 – 1.9 (Light)"
			}
			return "sec-comp-0", "<1", "🧠 Under 1.0 / Unrated"

		case "min_players":
			p := g.MinPlayers
			if p <= 0 {
				return "sec-min-any", "Any", "👥 Any Player Count"
			} else if p >= 6 {
				return "sec-min-6plus", "6+", "👥 6+ Players Minimum"
			}
			suf := "s"
			if p == 1 {
				suf = ""
			}
			return fmt.Sprintf("sec-min-%d", p), fmt.Sprintf("%dP", p), fmt.Sprintf("👥 %d Player%s Minimum", p, suf)

		case "max_players":
			p := g.MaxPlayers
			if p <= 0 {
				return "sec-max-any", "Any", "👥 Any Player Count"
			} else if p >= 8 {
				return "sec-max-8plus", "8+", "👥 Up to 8+ Players"
			}
			return fmt.Sprintf("sec-max-%d", p), fmt.Sprintf("%dP", p), fmt.Sprintf("👥 Up to %d Players", p)

		default: // "name"
			trimmed := strings.TrimSpace(g.Name)
			if len(trimmed) == 0 {
				return "sec-num", "#", "# (Numbers & Symbols)"
			}
			firstRune := []rune(trimmed)[0]
			upper := unicode.ToUpper(firstRune)
			if unicode.IsLetter(upper) {
				s := string(upper)
				return "sec-" + strings.ToLower(s), s, s
			}
			return "sec-num", "#", "# (Numbers & Symbols)"
		}
	}

	var groups []SectionGroup
	groupMap := make(map[string]int)

	for _, g := range games {
		k, lbl, ttl := getSectionInfo(&g)
		idx, exists := groupMap[k]
		if !exists {
			idx = len(groups)
			groupMap[k] = idx
			sec := QuickJumpSection{
				Key:   k,
				Label: lbl,
				Title: ttl,
				Count: 0,
			}
			groups = append(groups, SectionGroup{
				Section: sec,
				Games:   nil,
			})
		}
		groups[idx].Games = append(groups[idx].Games, g)
		groups[idx].Section.Count++
	}

	sections := make([]QuickJumpSection, len(groups))
	for i, grp := range groups {
		sections[i] = grp.Section
	}

	return sections, groups
}

func (h *Handler) populateAuthData(r *http.Request, data *PageData) {
	data.OIDCEnabled = h.cfg.OIDCEnabled
	data.IsAuthenticated = middleware.IsAuthenticated(r, h.cfg)
	data.IsAdmin = middleware.IsAdmin(r, h.cfg)
	data.User = middleware.UserFromContext(r.Context())
	data.CanManageCollection = middleware.CanManageCollection(r, h.cfg)
	data.LocalDevMode = h.cfg.LocalDevMode
	data.DevUser = middleware.CurrentUserID(r, h.cfg)
	data.BGListsURL = h.bglistsLink()
}

// bglistsLink returns the bglists URL for the header when an admin has
// enabled the bglists integration, otherwise "".
func (h *Handler) bglistsLink() string {
	if !h.db.GetSettingBool("bglists_enabled", false) {
		return ""
	}
	u, _ := h.db.GetSetting("bglists_url", "")
	return u
}

func (h *Handler) resolveCollectionUser(r *http.Request) (string, string) {
	val := strings.TrimSpace(r.URL.Query().Get("collection"))
	if val == "" {
		currentUserID := middleware.CurrentUserID(r, h.cfg)
		if currentUserID != "" && h.db.UserHasCollection(currentUserID) {
			val = currentUserID
		} else {
			settings := h.db.GetAdminSettings()
			if settings.DefaultCollection != "" {
				val = settings.DefaultCollection
			} else if h.cfg.DefaultOwner != "" {
				val = h.cfg.DefaultOwner
			} else {
				val = "all"
			}
		}
	}
	if val == "all" || val == "library" || val == "*" {
		return "all", ""
	}
	return val, val
}

func (h *Handler) HandleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	q := r.URL.Query().Get("q")
	players, _ := strconv.Atoi(r.URL.Query().Get("players"))
	minComp := 0.0
	maxComp := 5.0
	if minStr := r.URL.Query().Get("min_complexity"); minStr != "" {
		if v, err := strconv.ParseFloat(minStr, 64); err == nil {
			minComp = v
		}
	}
	if maxStr := r.URL.Query().Get("max_complexity"); maxStr != "" {
		if v, err := strconv.ParseFloat(maxStr, 64); err == nil {
			maxComp = v
		}
	}

	sortBy := r.URL.Query().Get("sort_by")
	if sortBy == "" {
		sortBy = "name"
	}
	sortOrder := r.URL.Query().Get("sort_order")
	if sortOrder == "" {
		sortOrder = "asc"
	}

	selectedColl, collectionUser := h.resolveCollectionUser(r)

	games, err := h.db.ListBaseGames(q, players, minComp, maxComp, sortBy, sortOrder, collectionUser)
	if err != nil {
		log.Printf("Error listing games: %v", err)
		http.Error(w, "Failed to load games", http.StatusInternalServerError)
		return
	}

	totalGames, totalExpansions, err := h.db.CountGamesAndExpansions(collectionUser)
	if err != nil {
		log.Printf("Error counting collection: %v", err)
	}

	allCollections, err := h.db.ListAllCollections()
	if err != nil {
		log.Printf("Error listing collections: %v", err)
	}

	baseURL := h.getBaseURL(r)
	gameViews := h.toGameViews(games, baseURL)
	sections, sectionGroups := buildQuickJumpSections(gameViews, sortBy, sortOrder)

	data := PageData{
		Title:                 "Board Game Rule Tags",
		Games:                 gameViews,
		Sections:              sections,
		SectionGroups:         sectionGroups,
		TotalCount:            len(games),
		TotalGames:            totalGames,
		TotalExpansions:       totalExpansions,
		AvailableCollections:  allCollections,
		CollectionDisplayName: collDisplayName(collectionUser, allCollections),
		SelectedCollection:    selectedColl,
		CurrentCollectionUser: collectionUser,
		SearchQuery:           q,
		PlayerCount:           players,
		MinComplexity:         minComp,
		MaxComplexity:         maxComp,
		SortBy:                sortBy,
		SortOrder:             sortOrder,
		BaseURL:               baseURL,
		ActiveNav:             "catalog",
	}
	h.populateAuthData(r, &data)

	if err := h.pages["index.html"].ExecuteTemplate(w, "layout.html", data); err != nil {
		log.Printf("Template execution error: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *Handler) HandleGameRoute(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/games/")
	parts := strings.Split(strings.Trim(trimmed, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}

	gameID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	game, docs, expansions, err := h.db.GetGameWithDetails(gameID)
	if err != nil {
		log.Printf("Error loading game details for %d: %v", gameID, err)
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	if game == nil {
		http.NotFound(w, r)
		return
	}

	var parentGame *database.Game
	if game.ParentID != nil {
		p, err := h.db.GetGame(*game.ParentID)
		if err == nil {
			parentGame = p
		}
	}

	if h.db.GetSettingBool("hide_game_title_in_expansions", false) {
		for i := range expansions {
			expansions[i].DisplayName = database.FormatExpansionName(expansions[i].Name, game.Name)
		}
	}

	baseURL := h.getBaseURL(r)
	rulesHubURL := fmt.Sprintf("%s/games/%d/rules", baseURL, game.ID)
	primaryURL := fmt.Sprintf("%s/rules/%s", baseURL, game.URL)
	if len(docs) > 0 && docs[0].Filename != "" {
		primaryURL = fmt.Sprintf("%s/rules/%s", baseURL, docs[0].Filename)
	}

	gv := GameView{
		Game:            *game,
		RulesHubURL:     rulesHubURL,
		QRCodeURL:       fmt.Sprintf("/qr?url=%s", rulesHubURL),
		PrimaryRulesURL: primaryURL,
		Documents:       docs,
		Expansions:      expansions,
		ParentGame:      parentGame,
	}

	// Populate expansion documents for games that have expansions
	var expFiles []ExpansionFilesView
	for _, exp := range expansions {
		eDocs, err := h.db.ListDocuments(exp.ID)
		if err != nil {
			log.Printf("Error loading documents for expansion %d: %v", exp.ID, err)
		}
		if len(eDocs) == 0 && exp.URL != "" {
			eDocs = []database.GameDocument{
				{
					GameID:    exp.ID,
					Title:     "Rulebook",
					Category:  "expansion",
					Filename:  exp.URL,
					IsPrimary: true,
				},
			}
		}
		expFiles = append(expFiles, ExpansionFilesView{
			Expansion:   exp,
			DisplayName: exp.DisplayName,
			Documents:   eDocs,
		})
	}

	data := PageData{
		Title:          fmt.Sprintf("%s - Rules & Docs", game.Name),
		Game:           &gv,
		ParentGame:     parentGame,
		Documents:      docs,
		Expansions:     expansions,
		ExpansionFiles: expFiles,
		BaseURL:        baseURL,
		ActiveNav:      "rules",
	}
	h.populateAuthData(r, &data)

	if err := h.pages["rules_hub.html"].ExecuteTemplate(w, "layout.html", data); err != nil {
		log.Printf("Rules hub template execution error: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *Handler) HandleGames(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	players, _ := strconv.Atoi(r.URL.Query().Get("players"))
	minComp := 0.0
	maxComp := 5.0
	if minStr := r.URL.Query().Get("min_complexity"); minStr != "" {
		if v, err := strconv.ParseFloat(minStr, 64); err == nil {
			minComp = v
		}
	}
	if maxStr := r.URL.Query().Get("max_complexity"); maxStr != "" {
		if v, err := strconv.ParseFloat(maxStr, 64); err == nil {
			maxComp = v
		}
	}

	sortBy := r.URL.Query().Get("sort_by")
	if sortBy == "" {
		sortBy = "name"
	}
	sortOrder := r.URL.Query().Get("sort_order")
	if sortOrder == "" {
		sortOrder = "asc"
	}

	selectedColl, collectionUser := h.resolveCollectionUser(r)

	games, err := h.db.ListBaseGames(q, players, minComp, maxComp, sortBy, sortOrder, collectionUser)
	if err != nil {
		log.Printf("Error listing games: %v", err)
		http.Error(w, "Failed to filter games", http.StatusInternalServerError)
		return
	}

	baseURL := h.getBaseURL(r)
	gameViews := h.toGameViews(games, baseURL)
	sections, sectionGroups := buildQuickJumpSections(gameViews, sortBy, sortOrder)

	data := PageData{
		Games:                 gameViews,
		Sections:              sections,
		SectionGroups:         sectionGroups,
		TotalCount:            len(games),
		SelectedCollection:    selectedColl,
		CurrentCollectionUser: collectionUser,
		SearchQuery:           q,
		PlayerCount:           players,
		MinComplexity:         minComp,
		MaxComplexity:         maxComp,
		SortBy:                sortBy,
		SortOrder:             sortOrder,
		BaseURL:               baseURL,
	}

	if err := h.partials.ExecuteTemplate(w, "game_grid.html", data); err != nil {
		log.Printf("Partial template error: %v", err)
		http.Error(w, "Render error", http.StatusInternalServerError)
	}
}

func (h *Handler) HandleStickers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	players, _ := strconv.Atoi(r.URL.Query().Get("players"))

	var games []database.Game
	var err error

	gameIDStr := r.URL.Query().Get("game_id")
	if gameIDStr != "" {
		if gid, parseErr := strconv.ParseInt(gameIDStr, 10, 64); parseErr == nil {
			targetGame, getErr := h.db.GetGame(gid)
			if getErr == nil && targetGame != nil {
				games = []database.Game{*targetGame}
			}
		}
	}

	if games == nil {
		games, err = h.db.ListGames(q, players)
		if err != nil {
			log.Printf("Error listing games for stickers: %v", err)
			http.Error(w, "Failed to load games", http.StatusInternalServerError)
			return
		}
	}

	baseURL := h.getBaseURL(r)
	title := "Print Game Box Stickers"
	if len(games) == 1 && gameIDStr != "" {
		title = fmt.Sprintf("Print %s Sticker", games[0].Name)
	}

	data := PageData{
		Title:       title,
		Games:       h.toGameViews(games, baseURL),
		TotalCount:  len(games),
		SearchQuery: q,
		PlayerCount: players,
		BaseURL:     baseURL,
		ActiveNav:   "stickers",
	}
	h.populateAuthData(r, &data)

	if err := h.pages["stickers.html"].ExecuteTemplate(w, "layout.html", data); err != nil {
		log.Printf("Template execution error: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func (h *Handler) HandleBackupModal(w http.ResponseWriter, r *http.Request) {
	backups, err := backup.ListBackups(h.cfg.BackupDir)
	if err != nil {
		log.Printf("Error listing backups: %v", err)
	}

	data := PageData{
		Backups: backups,
	}

	if err := h.partials.ExecuteTemplate(w, "backup_modal.html", data); err != nil {
		log.Printf("Backup modal template error: %v", err)
		http.Error(w, "Render error", http.StatusInternalServerError)
	}
}

func (h *Handler) HandleCreateBackup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	meta, err := backup.CreateBackup(h.db, h.cfg.BackupDir, h.cfg.BackupRetention)
	if err != nil {
		log.Printf("Manual backup error: %v", err)
		http.Error(w, "Backup creation failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	log.Printf("Manual backup created: %s (%d games)", meta.FileName, meta.GameCount)

	backups, _ := backup.ListBackups(h.cfg.BackupDir)
	data := PageData{
		Backups: backups,
		Message: fmt.Sprintf("Backup %s created successfully!", meta.FileName),
	}

	_ = h.partials.ExecuteTemplate(w, "backup_modal.html", data)
}

func (h *Handler) HandleRestoreBackup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	filename := r.FormValue("filename")
	if filename == "" || strings.Contains(filename, "/") || strings.Contains(filename, "..") {
		http.Error(w, "Invalid backup filename", http.StatusBadRequest)
		return
	}

	filePath := filepath.Join(h.cfg.BackupDir, filename)
	if err := backup.RestoreBackup(h.db, filePath); err != nil {
		log.Printf("Restore error: %v", err)
		http.Error(w, "Restore failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	log.Printf("Restored database from %s", filename)

	w.Header().Set("HX-Refresh", "true")
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) HandleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"ok"}`))
}

func (h *Handler) HandleManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/manifest+json")
	http.ServeFile(w, r, filepath.Join(h.cfg.StaticDir, "manifest.webmanifest"))
}

func (h *Handler) HandleServiceWorker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript")
	w.Header().Set("Service-Worker-Allowed", "/")
	http.ServeFile(w, r, filepath.Join(h.cfg.StaticDir, "js", "sw.js"))
}

func collDisplayName(userID string, colls []database.CollectionOption) string {
	if userID == "" || userID == "all" {
		return ""
	}
	for _, c := range colls {
		if c.UserID == userID {
			return c.DisplayName
		}
	}
	return userID
}
