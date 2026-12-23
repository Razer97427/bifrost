package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed ui
var uiFS embed.FS

// server : la page locale et ses points d'entrée JSON (/ui/*). Les /api/*
// sont ceux de Draupnirr, atteints via le Client — jamais exposés ici.
type server struct {
	mux        *http.ServeMux
	configPath string

	mu     sync.Mutex
	cfg    *Config
	me     map[string]any
	jobs   map[string]*job
	nextID int
	// Mot de passe SSH de la session : jamais écrit sur disque.
	sshPassword string
	// Hors loopback : la page exige le mot de passe local (auth.go).
	requireAuth bool
	sess        *sessions
	// Lot en cours ou terminé (batch.go).
	batch *batchJob
	// .torrent déjà créés (cache.go).
	cache *torrentCache
	// Ce que Bifröst a fait et décidé (history.go).
	hist *history
	// Dernière vérification de mise à jour (24 h de cache).
	update        *release
	updateChecked time.Time
}

// job : une préparation en cours (hachage, mediainfo, analyse), interrogée
// par la page jusqu'à `done`.
type job struct {
	ID        string          `json:"id"`
	Path      string          `json:"path"`
	Step      string          `json:"step"`
	Done      bool            `json:"done"`
	Error     string          `json:"error,omitempty"`
	Progress  [2]int64        `json:"progress"`
	Torrent   *Torrent        `json:"torrent,omitempty"`
	MainFile  string          `json:"main_file,omitempty"`
	MediaInfo string          `json:"-"`
	Exported  bool            `json:"exported"`
	MediaErr  string          `json:"mediainfo_error,omitempty"`
	Analysis  json.RawMessage `json:"analysis,omitempty"`
	// Album : mediainfo de tout le dossier, analyse en catégorie Musique.
	Music    bool   `json:"music"`
	Category string `json:"category,omitempty"`
	Episode  string `json:"episode,omitempty"` // saison ou épisode lu dans le nom (S06, S01E03)
	raw      []byte
}

func newServer(cfg *Config, configPath string) *server {
	s := &server{mux: http.NewServeMux(), cfg: cfg, configPath: configPath, jobs: map[string]*job{}, sess: newSessions(), cache: newTorrentCache(configPath), hist: newHistory(configPath)}
	sub, _ := fs.Sub(uiFS, "ui")
	s.mux.Handle("/", http.FileServer(http.FS(sub)))
	// Jeton déjà enregistré : on se connecte tout de suite, sans attendre la
	// page — la connexion ne se demande qu'une fois, au premier lancement.
	if cfg.SiteURL != "" && cfg.APIToken != "" {
		go func() {
			if me, err := newClient(cfg.SiteURL, cfg.APIToken).Me(context.Background()); err == nil {
				s.mu.Lock()
				s.me = me
				s.mu.Unlock()
			}
		}()
	}
	s.mux.HandleFunc("GET /ui/state", s.state)
	s.mux.HandleFunc("POST /ui/connect", s.connect)
	s.mux.HandleFunc("POST /ui/settings", s.settings)
	s.mux.HandleFunc("POST /ui/login", s.login)
	s.mux.HandleFunc("POST /ui/password", s.password)
	s.mux.HandleFunc("POST /ui/client/test", s.clientTest)
	s.mux.HandleFunc("GET /ui/client/list", s.clientList)
	s.mux.HandleFunc("GET /ui/client/detect", s.clientDetect)
	s.mux.HandleFunc("POST /ui/update", s.doUpdate)
	s.mux.HandleFunc("POST /ui/batch/start", s.batchStartHandler)
	s.mux.HandleFunc("POST /ui/batch/reseed", s.reseed)
	s.mux.HandleFunc("POST /ui/batch/stop", s.batchStopHandler)
	s.mux.HandleFunc("GET /ui/batch/status", s.batchStatusHandler)
	s.mux.HandleFunc("GET /ui/batch/list", s.batchListHandler)
	s.mux.HandleFunc("POST /ui/batch/choice", s.batchChoiceHandler)
	s.mux.HandleFunc("GET /ui/crossseed/scan", s.crossScan)
	s.mux.HandleFunc("POST /ui/crossseed/add", s.crossAdd)
	s.mux.HandleFunc("POST /ui/ssh/test", s.sshTest)
	s.mux.HandleFunc("POST /ui/ssh/accept", s.sshAccept)
	s.mux.HandleFunc("GET /ui/browse", s.browse)
	s.mux.HandleFunc("POST /ui/prepare", s.prepare)
	s.mux.HandleFunc("GET /ui/job/{id}", s.jobStatus)
	s.mux.HandleFunc("GET /ui/job/{id}/mediainfo", s.jobMediaInfo)
	s.mux.HandleFunc("POST /ui/analyze", s.analyze)
	s.mux.HandleFunc("GET /ui/categories", s.categories)
	s.mux.HandleFunc("GET /ui/tmdb", s.tmdb)
	s.mux.HandleFunc("GET /ui/tmdb-images", s.tmdbImages)
	s.mux.HandleFunc("GET /ui/musicbrainz", s.musicbrainz)
	s.mux.HandleFunc("GET /ui/presentations", s.presentations)
	s.mux.HandleFunc("POST /ui/preview", s.preview)
	s.mux.HandleFunc("POST /ui/publish", s.publish)
	return s
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// La page n'est servie qu'à son propre navigateur : refuser les requêtes
	// venant d'un autre site (un onglet malveillant ne doit pas publier).
	if origin := r.Header.Get("Origin"); origin != "" && !strings.HasSuffix(origin, "//"+r.Host) {
		http.Error(w, "origine refusée", http.StatusForbidden)
		return
	}
	// Barrière du mot de passe local : la page et son état passent (ils
	// affichent l'écran de connexion), tout le reste exige la session.
	if s.requireAuth && strings.HasPrefix(r.URL.Path, "/ui/") && !s.sess.valid(r) {
		s.mu.Lock()
		noPassword := s.cfg.UIPasswordHash == ""
		s.mu.Unlock()
		allowed := r.URL.Path == "/ui/state" || r.URL.Path == "/ui/login" || (noPassword && r.URL.Path == "/ui/password")
		if !allowed {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "mot de passe local requis"})
			return
		}
	}
	// La page change à chaque version : le navigateur la redemande toujours
	// (sinon un app.js d'avant la mise à jour peut survivre au redémarrage).
	if !strings.HasPrefix(r.URL.Path, "/ui/") {
		w.Header().Set("Cache-Control", "no-cache")
	}
	s.mux.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	var ae *apiError
	if errors.As(err, &ae) {
		status = ae.Status
	} else if _, ok := err.(*os.PathError); ok {
		status = http.StatusBadRequest
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func (s *server) client() (*Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.SiteURL == "" || s.cfg.APIToken == "" {
		return nil, errors.New("pas encore connecté à Draupnirr")
	}
	return newClient(s.cfg.SiteURL, s.cfg.APIToken), nil
}

func (s *server) state(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	cfg := *s.cfg
	me := s.me
	s.mu.Unlock()
	cfg.APIToken = "" // jamais renvoyé à la page
	cfg.Client.Password = ""
	cfg.UIPasswordHash = ""
	locked := s.requireAuth && !s.sess.valid(r)
	var upd *release
	if !locked {
		upd = s.pendingUpdate(r.Context())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":          Version,
		"config":           cfg,
		"connected":        me != nil,
		"me":               me,
		"mediainfo":        mediaInfoAvailable(),
		"mediainfo_hint":   mediaInfoInstallHint(),
		"has_token":        s.cfg.APIToken != "",
		"ssh_password_set": s.sshPassword != "",
		"locked":           locked,
		"needs_password":   s.requireAuth && s.cfg.UIPasswordHash == "",
		"in_docker":        inDocker(),
		"auto_update":      s.cfg.autoUpdate(),
		"update":           upd,
	})
}

func (s *server) connect(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SiteURL string `json:"site_url"`
		Token   string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, err)
		return
	}
	in.SiteURL = strings.TrimRight(strings.TrimSpace(in.SiteURL), "/")
	in.Token = strings.TrimSpace(in.Token)
	if in.Token == "" {
		s.mu.Lock()
		in.Token = s.cfg.APIToken
		s.mu.Unlock()
	}
	if !strings.HasPrefix(in.SiteURL, "http") || in.Token == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "adresse du site et jeton requis"})
		return
	}
	me, err := newClient(in.SiteURL, in.Token).Me(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	s.mu.Lock()
	s.cfg.SiteURL, s.cfg.APIToken, s.me = in.SiteURL, in.Token, me
	err = saveConfig(s.configPath, s.cfg)
	s.mu.Unlock()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"me": me})
}

func (s *server) settings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		OutDir           string        `json:"out_dir"`
		Source           string        `json:"source"`
		SSH              *SSHConfig    `json:"ssh"`
		Password         string        `json:"password"`
		Client           *ClientConfig `json:"client"`
		AutoUpdate       *bool         `json:"auto_update"`
		BatchIntroHidden *bool         `json:"batch_intro_hidden"`
		Exclude          *excludes     `json:"exclude"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, err)
		return
	}
	var skip excludes
	if in.Exclude != nil {
		var err error
		if skip, err = in.Exclude.clean(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
	}
	s.mu.Lock()
	s.applySettings(in.OutDir, in.Source, in.SSH, in.Password)
	if in.Client != nil {
		if in.Client.Password == "" {
			in.Client.Password = s.cfg.Client.Password // champ vide = inchangé
		}
		s.cfg.Client = *in.Client
	}
	if in.AutoUpdate != nil {
		s.cfg.AutoUpdate = in.AutoUpdate
	}
	if in.BatchIntroHidden != nil {
		s.cfg.BatchIntroHidden = *in.BatchIntroHidden
	}
	if in.Exclude != nil {
		s.cfg.Exclude = skip
	}
	err := saveConfig(s.configPath, s.cfg)
	s.mu.Unlock()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"ok": "1"})
}

// applySettings : à appeler sous s.mu. Un changement de source oublie le
// dernier dossier (il appartenait à l'autre machine).
func (s *server) applySettings(outDir, source string, sshCfg *SSHConfig, password string) {
	if strings.TrimSpace(outDir) != "" {
		s.cfg.OutDir = strings.TrimSpace(outDir)
	}
	if source == "local" || source == "ssh" {
		if source != s.cfg.Source {
			s.cfg.LastDir = ""
		}
		s.cfg.Source = source
	}
	if sshCfg != nil {
		hostKey := s.cfg.SSH.HostKey
		if sshCfg.Host != s.cfg.SSH.Host || sshCfg.Port != s.cfg.SSH.Port {
			hostKey = "" // autre machine, autre clé d'hôte
		}
		s.cfg.SSH = *sshCfg
		s.cfg.SSH.HostKey = hostKey
	}
	if password != "" {
		s.sshPassword = password
	}
}

// source : la mise en œuvre courante (ce poste ou la seedbox).
func (s *server) source() fileSource {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.Source == "ssh" {
		return &remoteSource{cfg: s.cfg.SSH, password: s.sshPassword, skip: s.cfg.Exclude}
	}
	return localSource{skip: s.cfg.Exclude}
}

func (s *server) sshTest(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SSH      SSHConfig `json:"ssh"`
		Password string    `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, err)
		return
	}
	s.mu.Lock()
	s.applySettings("", "", &in.SSH, in.Password)
	_ = saveConfig(s.configPath, s.cfg)
	cfg, password := s.cfg.SSH, s.sshPassword
	s.mu.Unlock()

	client, err := dialSSH(&cfg, password)
	if err != nil {
		var hk *hostKeyError
		if errors.As(err, &hk) {
			writeJSON(w, http.StatusOK, map[string]any{"steps": []testStep{{Label: "Clé d'hôte", OK: false, Detail: hk.Error()}}, "hostkey": hk})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"steps": []testStep{{Label: "Connexion SSH", OK: false, Detail: err.Error()}}})
		return
	}
	defer client.Close()
	writeJSON(w, http.StatusOK, map[string]any{"steps": deployAgent(r.Context(), client, cfg.DataDir)})
}

// sshAccept : le membre a lu l'empreinte et l'accepte (TOFU explicite).
func (s *server) sshAccept(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Key string `json:"key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "clé d'hôte requise"})
		return
	}
	s.mu.Lock()
	s.cfg.SSH.HostKey = in.Key
	err := saveConfig(s.configPath, s.cfg)
	s.mu.Unlock()
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"ok": "1"})
}

func (s *server) browse(w http.ResponseWriter, r *http.Request) {
	src := s.source()
	path := r.URL.Query().Get("path")
	if path == "" {
		s.mu.Lock()
		path = s.cfg.LastDir
		s.mu.Unlock()
	}
	if path == "" {
		path = src.Home()
	}
	list := src.List
	if r.URL.Query().Get("dirs") != "" {
		list = src.Dirs // sélecteur de dossier : pas de taille, réponse immédiate
	}
	entries, err := list(r.Context(), path)
	if err != nil {
		fail(w, err)
		return
	}
	parent := filepath.Dir(path)
	if _, remote := src.(*remoteSource); remote {
		parent = pathDir(path)
	}
	// peek : simple coup d'œil (arborescence de la loupe), le dossier de l'onglet Upload ne bouge pas.
	s.mu.Lock()
	if r.URL.Query().Get("peek") == "" {
		s.cfg.LastDir = path
		_ = saveConfig(s.configPath, s.cfg)
	}
	source := s.cfg.Source
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"path": path, "parent": parent, "entries": entries, "source": source})
}

func pathDir(p string) string {
	p = strings.TrimRight(p, "/")
	if i := strings.LastIndex(p, "/"); i > 0 {
		return p[:i]
	}
	return "/"
}

// prepare : lance en arrière-plan hachage + mediainfo + première analyse.
func (s *server) prepare(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Path     string `json:"path"`
		Category string `json:"category"`
		Hash     string `json:"hash"` // torrent déjà dans le client : export sans re-hachage
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Path == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "chemin requis"})
		return
	}
	c, err := s.client()
	if err != nil {
		fail(w, err)
		return
	}
	src := s.source()
	sourceTag := "DRAUPNIRR"
	s.mu.Lock()
	if tag, ok := s.me["source_tag"].(string); ok && tag != "" {
		sourceTag = tag
	}
	s.nextID++
	j := &job{ID: fmt.Sprint(s.nextID), Path: in.Path, Step: "hachage"}
	s.jobs[j.ID] = j
	s.pruneJobs()
	clientCfg := s.cfg.Client
	s.mu.Unlock()

	go func() {
		ctx := context.Background()
		var raw []byte
		var err error
		// Exporté depuis le client puis re-scellé : pas de re-hachage. Si le
		// client ne sait pas exporter, on hache les données comme d'habitude.
		if in.Hash != "" {
			if tc, cerr := newTorrentClient(clientCfg); cerr == nil && tc != nil {
				if orig, eerr := tc.Export(ctx, in.Hash); eerr == nil {
					raw, err = resealTorrent(orig, sourceTag)
					s.mu.Lock()
					j.Exported = err == nil
					s.mu.Unlock()
				}
			}
		}
		if raw == nil {
			var cached bool
			raw, cached, err = s.makeTorrentCached(ctx, src, in.Path, sourceTag, 0, func(done, total int64) {
				s.mu.Lock()
				j.Progress = [2]int64{done, total}
				s.mu.Unlock()
			})
			if cached {
				s.mu.Lock()
				j.Step = "torrent repris du cache"
				s.mu.Unlock()
			}
		}
		s.mu.Lock()
		if err != nil {
			j.Error, j.Done = err.Error(), true
			s.mu.Unlock()
			return
		}
		j.raw = raw
		j.Torrent, _ = parseTorrent(raw)
		j.MainFile = src.MainFile(in.Path, j.Torrent)
		if j.Torrent != nil {
			j.Episode = episodeOf(j.Torrent.Name)
		}
		ep := j.Episode
		// Le plus gros fichier est une piste : c'est un album. MediaInfo lit
		// alors tout le dossier (un objet par piste) et l'analyse se fait en
		// Musique — sauf si le membre a déjà choisi une catégorie Musique.
		j.Music = audioExt[extOf(j.MainFile)]
		target, category := j.MainFile, in.Category
		if j.Music {
			target = in.Path
			if !strings.HasPrefix(category, "musique") {
				category = "musique-album"
			}
		}
		j.Step = "mediainfo"
		s.mu.Unlock()

		mi, merr := src.MediaInfo(ctx, target)
		s.mu.Lock()
		if merr != nil {
			j.MediaErr = merr.Error()
		}
		j.MediaInfo = mi
		j.Step = "analyse"
		s.mu.Unlock()

		fields := map[string][]string{"category": {category}, "mediainfo": {mi}}
		if ep != "" {
			fields["episode"] = []string{ep}
		}
		out, aerr := c.Analyze(ctx, raw, fields)
		// Catégorie choisie par Bifröst : on suit celle que Draupnirr propose
		// d'après les pistes (FLAC, Album, OST).
		if aerr == nil && category != in.Category {
			var a analysis
			if json.Unmarshal(out, &a) == nil && a.Music != nil && a.Music.SuggestedCategory != "" && a.Music.SuggestedCategory != category {
				category = a.Music.SuggestedCategory
				fields["category"] = []string{category}
				out, aerr = c.Analyze(ctx, raw, fields)
			}
		}
		s.mu.Lock()
		if aerr != nil {
			j.Error = aerr.Error()
		}
		j.Category = category
		j.Analysis, j.Done, j.Step = out, true, "prêt"
		s.mu.Unlock()
	}()
	writeJSON(w, http.StatusAccepted, map[string]string{"job": j.ID})
}

func (s *server) jobStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	j, ok := s.jobs[r.PathValue("id")]
	var snapshot job
	if ok {
		snapshot = *j
	}
	s.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "préparation inconnue"})
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

// maxJobs : préparations terminées gardées en mémoire (torrent, MediaInfo, analyse).
// La loupe en lance une par ligne revue ; sans purge, une longue revue les accumulait toutes.
// ponytail: compte fixe, pas d'âge ; un délai si quelqu'un remonte à une préparation ancienne.
const maxJobs = 50

// pruneJobs : oublie les préparations terminées les plus anciennes au-delà de maxJobs (sous s.mu).
func (s *server) pruneJobs() {
	var done []int
	for id, j := range s.jobs {
		if n, err := strconv.Atoi(id); err == nil && j.Done {
			done = append(done, n)
		}
	}
	if len(done) <= maxJobs {
		return
	}
	sort.Ints(done)
	for _, n := range done[:len(done)-maxJobs] {
		delete(s.jobs, strconv.Itoa(n))
	}
}

// jobMediaInfo : rapport MediaInfo (JSON brut) lu par la préparation, pour
// la section MediaInfo de l'Uploader et de la loupe. Gardé hors de jobStatus,
// interrogé toutes les 500 ms.
func (s *server) jobMediaInfo(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	j, ok := s.jobs[r.PathValue("id")]
	var mi string
	if ok {
		mi = j.MediaInfo
	}
	s.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "préparation inconnue"})
		return
	}
	if mi == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "rapport MediaInfo absent"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, mi)
}

// formFields : la page envoie un objet plat {category, facets:{source:…}, …}
// qu'on aplatit en champs de formulaire Laravel (facets[source]).
func formFields(in map[string]any) map[string][]string {
	out := map[string][]string{}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, vv := range x {
				key := k
				if prefix != "" {
					key = prefix + "[" + k + "]"
				}
				walk(key, vv)
			}
		case []any:
			for i, vv := range x {
				walk(fmt.Sprintf("%s[%d]", prefix, i), vv)
			}
		case nil:
		case bool:
			if x {
				out[prefix] = []string{"1"}
			}
		case float64:
			out[prefix] = []string{strings.TrimSuffix(fmt.Sprintf("%.0f", x), ".")}
		default:
			out[prefix] = []string{fmt.Sprint(x)}
		}
	}
	walk("", in)
	return out
}

// analyze : ré-analyse à chaque changement de la fiche (facettes, œuvre…).
func (s *server) analyze(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, err)
		return
	}
	jobID, _ := in["job"].(string)
	delete(in, "job")
	s.mu.Lock()
	j, ok := s.jobs[jobID]
	var raw []byte
	var mi string
	if ok {
		raw, mi = j.raw, j.MediaInfo
	}
	s.mu.Unlock()
	if !ok || raw == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "préparation inconnue"})
		return
	}
	c, err := s.client()
	if err != nil {
		fail(w, err)
		return
	}
	fields := formFields(in)
	fields["mediainfo"] = []string{mi}
	out, err := c.Analyze(r.Context(), raw, fields)
	if err != nil {
		fail(w, err)
		return
	}
	s.mu.Lock()
	j.Analysis = out
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(out)
}

func (s *server) proxyJSON(w http.ResponseWriter, out json.RawMessage, err error) {
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(out)
}

func (s *server) categories(w http.ResponseWriter, r *http.Request) {
	c, err := s.client()
	if err != nil {
		fail(w, err)
		return
	}
	cats, err := c.Categories(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"categories": cats})
}

func (s *server) tmdb(w http.ResponseWriter, r *http.Request) {
	c, err := s.client()
	if err != nil {
		fail(w, err)
		return
	}
	out, err := c.TMDB(r.Context(), r.URL.Query().Get("q"), r.URL.Query().Get("type"))
	s.proxyJSON(w, out, err)
}

func (s *server) tmdbImages(w http.ResponseWriter, r *http.Request) {
	c, err := s.client()
	if err != nil {
		fail(w, err)
		return
	}
	q := r.URL.Query()
	out, err := c.TMDBImages(r.Context(), q.Get("id"), q.Get("type"), q.Get("episode"))
	s.proxyJSON(w, out, err)
}

// musicbrainz : éditions d'un album (artist, album, tracks) ou une édition (id).
func (s *server) musicbrainz(w http.ResponseWriter, r *http.Request) {
	c, err := s.client()
	if err != nil {
		fail(w, err)
		return
	}
	q := url.Values{}
	for _, k := range []string{"artist", "album", "tracks", "id"} {
		if v := strings.TrimSpace(r.URL.Query().Get(k)); v != "" {
			q.Set(k, v)
		}
	}
	out, err := c.MusicBrainz(r.Context(), q)
	s.proxyJSON(w, out, err)
}

func (s *server) presentations(w http.ResponseWriter, r *http.Request) {
	c, err := s.client()
	if err != nil {
		fail(w, err)
		return
	}
	out, err := c.Presentations(r.Context())
	s.proxyJSON(w, out, err)
}

func (s *server) preview(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Content, Format string
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, err)
		return
	}
	c, err := s.client()
	if err != nil {
		fail(w, err)
		return
	}
	html, err := c.Preview(r.Context(), in.Content, in.Format)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"html": html})
}

// publish : POST /api/upload puis récupération du .torrent personnalisé,
// déposé dans OutDir (l'ajout au client torrent arrive en v0.2).
func (s *server) publish(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, err)
		return
	}
	jobID, _ := in["job"].(string)
	nfoText, _ := in["nfo_text"].(string)
	delete(in, "job")
	delete(in, "nfo_text")
	s.mu.Lock()
	j, ok := s.jobs[jobID]
	var raw []byte
	var mi, name string
	if ok && j.Torrent != nil {
		raw, mi, name = j.raw, j.MediaInfo, j.Torrent.Name
	}
	outDir := s.cfg.OutDir
	s.mu.Unlock()
	if raw == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "préparation inconnue"})
		return
	}
	c, err := s.client()
	if err != nil {
		fail(w, err)
		return
	}
	fields := formFields(in)
	fields["mediainfo"] = []string{mi}
	res, err := c.Upload(r.Context(), raw, []byte(nfoText), fields)
	if err != nil {
		fail(w, err)
		return
	}
	saved := ""
	personalized, derr := c.Download(context.Background(), res.ID)
	if derr == nil {
		_ = os.MkdirAll(outDir, 0o755)
		saved = filepath.Join(outDir, sanitize(name)+".torrent")
		if werr := os.WriteFile(saved, personalized, 0o644); werr != nil {
			derr, saved = werr, ""
		}
	}
	resp := map[string]any{"result": res, "saved": saved, "url": s.cfg.SiteURL + "/torrents/" + res.ID, "at": time.Now().Format(time.RFC3339)}
	if derr != nil {
		resp["download_error"] = derr.Error()
	}
	// Remise au client sur les mêmes données : save_path = le dossier qui
	// contient la release (son nom est celui du torrent).
	s.mu.Lock()
	clientCfg := s.cfg.Client
	remote := s.cfg.Source == "ssh"
	s.mu.Unlock()
	if tc, cerr := newTorrentClient(clientCfg); cerr == nil && tc != nil && derr == nil {
		savePath := filepath.Dir(j.Path)
		if remote {
			savePath = pathDir(j.Path)
		}
		if aerr := addWithRetry(r.Context(), tc, personalized, savePath, clientCfg.SkipCheck, clientCfg.Label); aerr != nil {
			resp["client_error"] = aerr.Error()
		} else {
			resp["client_added"] = clientCfg.Type
		}
	} else if cerr != nil {
		resp["client_error"] = cerr.Error()
	}
	s.hist.record(publishEvent(s.source(), j, in, res, resp))
	writeJSON(w, http.StatusOK, resp)
}

// publishEvent : une publication faite à la main, avec les choix du membre
// (catégorie, œuvre, facettes) ; la description et le synopsis restent sur Draupnirr.
func publishEvent(src fileSource, j *job, in map[string]any, res *UploadResult, resp map[string]any) histEvent {
	e := histEvent{Kind: evPublish, Source: sourceName(src), Path: j.Path, Status: stPublished, ID: res.ID, URL: fmt.Sprint(resp["url"])}
	if j.Torrent != nil {
		e.Name, e.Size, e.InfoHash = j.Torrent.Name, j.Torrent.Size, j.Torrent.InfoHash
	}
	e.Category, _ = in["category"].(string)
	choices := map[string]any{}
	if meta, ok := in["meta"].(map[string]any); ok {
		for k, v := range meta {
			if k != "synopsis" && k != "poster_url" {
				choices[k] = v
			}
		}
		if t, _ := meta["work_title"].(string); t != "" {
			e.TMDB = t
			if y := fmt.Sprint(meta["year"]); y != "" && y != "<nil>" {
				e.TMDB += " (" + y + ")"
			}
		}
	}
	e.Data = choices
	switch {
	case resp["client_error"] != nil:
		e.Detail = "publié ; client : " + fmt.Sprint(resp["client_error"])
	case resp["client_added"] != nil:
		e.Detail = "publié et remis en seed"
	default:
		e.Detail = "publié"
	}
	return e
}

func sanitize(name string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(`/\:*?"<>|`, r) {
			return '_'
		}
		return r
	}, name)
}

// ---- mot de passe local, clients, mise à jour ----

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.sess.throttle()
	s.mu.Lock()
	hash := s.cfg.UIPasswordHash
	s.mu.Unlock()
	if hash == "" || !checkPassword(hash, in.Password) {
		s.sess.failed()
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "mot de passe refusé"})
		return
	}
	s.sess.succeeded()
	s.sess.issue(w)
	writeJSON(w, http.StatusOK, map[string]string{"ok": "1"})
}

// password : définit le mot de passe local (première fois), ou le change
// avec l'ancien.
func (s *server) password(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
		Current  string `json:"current"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if len(in.Password) < 8 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": errWeakPassword.Error()})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.UIPasswordHash != "" && !checkPassword(s.cfg.UIPasswordHash, in.Current) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "mot de passe actuel refusé"})
		return
	}
	s.cfg.UIPasswordHash = hashPassword(in.Password)
	if err := saveConfig(s.configPath, s.cfg); err != nil {
		fail(w, err)
		return
	}
	s.sess.issue(w)
	writeJSON(w, http.StatusOK, map[string]string{"ok": "1"})
}

func (s *server) clientTest(w http.ResponseWriter, r *http.Request) {
	var in ClientConfig
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, err)
		return
	}
	s.mu.Lock()
	if in.Password == "" {
		in.Password = s.cfg.Client.Password
	}
	s.cfg.Client = in
	_ = saveConfig(s.configPath, s.cfg)
	s.mu.Unlock()
	tc, err := newTorrentClient(in)
	if err != nil {
		fail(w, err)
		return
	}
	if tc == nil {
		writeJSON(w, http.StatusOK, map[string]string{"version": "aucun client : les .torrent iront dans le dossier de sortie"})
		return
	}
	v, err := tc.Test(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"version": v})
}

func (s *server) clientList(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	cfg := s.cfg.Client
	s.mu.Unlock()
	tc, err := newTorrentClient(cfg)
	if err != nil {
		fail(w, err)
		return
	}
	if tc == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "aucun client torrent configuré"})
		return
	}
	list, err := tc.List(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	s.mu.Lock()
	site := s.cfg.SiteURL
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"torrents": groupCrossSeeds(list, site), "exportable": cfg.Type == "qbittorrent"})
}

func (s *server) pendingUpdate(ctx context.Context) *release {
	s.mu.Lock()
	fresh := time.Since(s.updateChecked) < 24*time.Hour
	rel := s.update
	s.mu.Unlock()
	if fresh || Version == "dev" {
		return rel
	}
	rel, _ = checkUpdate(ctx)
	s.mu.Lock()
	s.update, s.updateChecked = rel, time.Now()
	s.mu.Unlock()
	return rel
}

func (s *server) doUpdate(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	busy := false
	for _, j := range s.jobs {
		if !j.Done {
			busy = true
		}
	}
	s.updateChecked = time.Time{}
	s.mu.Unlock()
	if busy {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "une préparation est en cours : réessaie après"})
		return
	}
	s.mu.Lock()
	if s.batch != nil && s.batch.Running {
		busy = true
	}
	s.mu.Unlock()
	if busy {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "un lot est en cours : réessaie après"})
		return
	}
	rel := s.pendingUpdate(r.Context())
	if rel == nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "déjà à jour"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "mise à jour vers " + rel.Version + ", redémarrage…"})
	go func() {
		time.Sleep(500 * time.Millisecond)
		if err := applyUpdate(context.Background(), rel); err != nil {
			fmt.Fprintln(os.Stderr, "mise à jour :", err)
		}
	}()
}

// clientEntry : une ligne de la liste « Depuis mon client ». Les cross-seeds
// (même chemin de données) sont fusionnés : une release, N trackers.
type clientEntry struct {
	ClientTorrent
	Copies      int  `json:"copies"`
	OnDraupnirr bool `json:"on_draupnirr"`
	// Tous les infohash des copies fusionnées : la copie Draupnirr en fait
	// partie même quand c'est une autre qui est affichée.
	Hashes []string `json:"hashes"`
}

func groupCrossSeeds(list []ClientTorrent, siteURL string) []clientEntry {
	host := ""
	if u, err := url.Parse(siteURL); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	byPath := map[string]*clientEntry{}
	var order []string
	for _, t := range list {
		key := strings.TrimRight(t.Path, "/")
		if key == "" {
			key = t.Hash
		}
		onSite := false
		for _, h := range t.Trackers {
			if host != "" && h == host {
				onSite = true
			}
		}
		if e, ok := byPath[key]; ok {
			e.Copies++
			e.Hashes = append(e.Hashes, strings.ToLower(t.Hash))
			e.OnDraupnirr = e.OnDraupnirr || onSite
			// Pour l'export, préférer une copie qui n'est PAS celle de Draupnirr
			// (son infohash est déjà pris) et qui est complète.
			if (e.ClientTorrent.Progress < 1 && t.Progress >= 1) || (onSite && !e.OnDraupnirr) {
				e.ClientTorrent = t
			}
			continue
		}
		byPath[key] = &clientEntry{ClientTorrent: t, Copies: 1, OnDraupnirr: onSite, Hashes: []string{strings.ToLower(t.Hash)}}
		order = append(order, key)
	}
	out := make([]clientEntry, 0, len(order))
	for _, k := range order {
		out = append(out, *byPath[k])
	}
	markSameFileOnSite(out)
	return out
}

// markSameFileOnSite reporte « déjà sur Draupnirr » sur les copies rangées
// ailleurs (dossiers cross-seed) : même nom et même taille qu'une release déjà
// sur le site. Seule la marque change, les lignes restent séparées.
func markSameFileOnSite(list []clientEntry) {
	type file struct {
		name string
		size int64
	}
	onSite := map[file]bool{}
	for _, e := range list {
		if e.OnDraupnirr && e.Size > 0 {
			onSite[file{e.Name, e.Size}] = true
		}
	}
	for i := range list {
		if onSite[file{list[i].Name, list[i].Size}] {
			list[i].OnDraupnirr = true
		}
	}
}

// ---- cross-seed ----

func (s *server) crossScan(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	cfg, site := s.cfg.Client, s.cfg.SiteURL
	s.mu.Unlock()
	tc, err := newTorrentClient(cfg)
	if err != nil {
		fail(w, err)
		return
	}
	if tc == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "configure d'abord un client torrent dans les Réglages"})
		return
	}
	c, err := s.client()
	if err != nil {
		fail(w, err)
		return
	}
	list, err := tc.List(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	rows, err := crossSeedScan(r.Context(), c, groupCrossSeeds(list, site))
	if err != nil {
		fail(w, err)
		return
	}
	matched := 0
	for _, row := range rows {
		if row.Match != nil {
			matched++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "matched": matched})
}

func hasHash(list []ClientTorrent, hash string) bool {
	for _, ct := range list {
		if strings.EqualFold(ct.Hash, hash) {
			return true
		}
	}
	return false
}

// crossAdd : télécharge le .torrent Draupnirr de la correspondance, vérifie
// que l'arborescence est bien sur le disque, puis l'ajoute au client sur ces
// données. Rien n'est haché ; le client re-vérifie sauf skip check.
func (s *server) crossAdd(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Path string `json:"path"`
		ID   string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Path == "" || in.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "chemin et id requis"})
		return
	}
	s.mu.Lock()
	cfg, site := s.cfg.Client, s.cfg.SiteURL
	s.mu.Unlock()
	tc, err := newTorrentClient(cfg)
	if err != nil || tc == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "aucun client torrent configuré"})
		return
	}
	c, err := s.client()
	if err != nil {
		fail(w, err)
		return
	}
	raw, err := c.Download(r.Context(), in.ID)
	if err != nil {
		fail(w, err)
		return
	}
	t, err := parseTorrent(raw)
	if err != nil {
		fail(w, err)
		return
	}
	if list, lerr := tc.List(r.Context()); lerr == nil {
		for _, ct := range list {
			if strings.EqualFold(ct.Hash, t.InfoHash) {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "déjà dans le client : ce torrent Draupnirr y est sous le même infohash (" + ct.State + ")"})
				return
			}
		}
	}
	problems, savePath, err := layoutProblems(r.Context(), s.source(), in.Path, t)
	if err != nil {
		fail(w, err)
		return
	}
	var undo func()
	detail := "ajouté au client sur "
	if len(problems) > 0 {
		_, remote := s.source().(*remoteSource)
		if cfg.LinkDir == "" || remote {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "arborescence différente, cross-seed refusé", "problems": problems})
			return
		}
		// Mêmes données sous d'autres noms : vérifiées puis hardliées.
		undo, err = linkLayout(r.Context(), raw, t, in.Path, cfg.LinkDir)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "arborescence différente, hardlinks impossibles : " + err.Error(), "problems": problems})
			return
		}
		savePath, detail = cfg.LinkDir, "données vérifiées, hardlinks créés et ajout au client sur "
	}
	if err := tc.Add(r.Context(), raw, savePath, cfg.SkipCheck, cfg.Label); err != nil {
		// Les liens ne sont retirés que si le client n'a vraiment pas le torrent.
		if undo != nil {
			if list, lerr := tc.List(context.WithoutCancel(r.Context())); lerr == nil && !hasHash(list, t.InfoHash) {
				undo()
			}
		}
		fail(w, err)
		return
	}
	s.hist.record(histEvent{Kind: evCrossSeed, Source: sourceName(s.source()), Path: in.Path, Name: t.Name, Size: t.Size, InfoHash: t.InfoHash,
		ID: in.ID, URL: site + "/torrents/" + in.ID, Detail: detail + savePath})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": t.Name, "infohash": t.InfoHash, "save_path": savePath, "linked": undo != nil})
}

// ---- mode lot ----

func (s *server) batchStartHandler(w http.ResponseWriter, r *http.Request) {
	var in batchOpts
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, err)
		return
	}
	if _, err := s.client(); err != nil {
		fail(w, err)
		return
	}
	j, err := s.batchStart(in)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"root": j.Root, "dry_run": j.DryRun})
}

// batchListHandler : le contenu du dossier que le lot parcourrait, pour que la
// page propose une case à cocher par entrée.
func (s *server) batchListHandler(w http.ResponseWriter, r *http.Request) {
	root := r.URL.Query().Get("path")
	if root == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "dossier requis"})
		return
	}
	src := s.source()
	entries, err := batchEntries(r.Context(), src, root, r.URL.Query().Get("music") == "1")
	if err != nil {
		fail(w, err)
		return
	}
	s.mu.Lock()
	if s.cfg.BatchDir != root {
		s.cfg.BatchDir = root
		_ = saveConfig(s.configPath, s.cfg)
	}
	s.mu.Unlock()
	// La dernière décision connue par entrée : la page l'affiche et décoche ce qui est déjà publié.
	type listed struct {
		DirEntry
		Last    *histEvent  `json:"last,omitempty"`
		Choice  *workChoice `json:"choice,omitempty"`  // pour rouvrir la loupe sur le choix fait
		Episode string      `json:"episode,omitempty"` // saison lue dans le nom (même œuvre pour plusieurs lignes)
	}
	out := make([]listed, len(entries))
	for i, e := range entries {
		out[i] = listed{e, s.hist.lastFor(sourceName(src), e.Path, e.Size), s.hist.choiceFor(sourceName(src), e.Path, e.Size), episodeOf(e.Name)}
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": root, "entries": out})
}

// batchChoiceHandler : l'œuvre (TMDB) ou l'édition (MusicBrainz) qu'un membre
// choisit pour une ligne du lot, depuis la loupe. Gardée dans l'historique,
// elle sert aux lots suivants ; la ligne passe « revu ». Forget l'oublie.
func (s *server) batchChoiceHandler(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Path   string      `json:"path"`
		Name   string      `json:"name"`
		Size   int64       `json:"size"`
		Choice *workChoice `json:"choice"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, err)
		return
	}
	bad := func(msg string) { writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg}) }
	if in.Path == "" {
		bad("release inconnue")
		return
	}
	e := histEvent{Kind: evChoice, Source: sourceName(s.source()), Path: in.Path, Name: in.Name, Size: in.Size,
		Status: stReview, Detail: "choix oublié : œuvre à choisir de nouveau"}
	prev := s.hist.choiceFor(e.Source, in.Path, in.Size)
	if in.Choice == nil && prev == nil {
		writeJSON(w, http.StatusOK, map[string]any{}) // rien à oublier : l'historique ne bouge pas
		return
	}
	if prev != nil && prev.Ignored {
		e.Detail = "n'est plus ignorée : à examiner au prochain lot"
	}
	if c := in.Choice; c != nil {
		switch {
		case c.Ignored:
			c = &workChoice{Ignored: true}
			e.Status, e.Detail, e.Choice = stIgnored, ignoredByHand, c
		case c.TMDBID > 0 && c.TMDBType.valid() && c.Title != "":
			e.TMDB = fmt.Sprintf("%s (%d)", c.Title, c.Year)
			e.Detail = "œuvre choisie : " + e.TMDB
		case c.MusicBrainzID != "" && c.Title != "":
			e.Edition = strings.TrimPrefix(c.Artist+" — "+c.Title, " — ")
			e.Detail = "édition choisie : " + e.Edition
		default:
			bad("œuvre TMDB (id, type movie ou tv, titre) ou édition MusicBrainz (id, titre) attendue")
			return
		}
		if !c.Ignored {
			e.Status, e.Choice = stReviewed, c
		}
	}
	s.hist.record(e)
	// Le tableau d'un lot terminé montre la ligne telle qu'elle est maintenant.
	s.mu.Lock()
	if j := s.batch; j != nil && !j.Running && j.source == e.Source {
		for _, row := range j.Rows {
			if row.Path == in.Path && row.Size == in.Size && row.Status != stPublished {
				row.Status, row.Detail, row.TMDB, row.Edition = e.Status, e.Detail, e.TMDB, e.Edition
			}
		}
	}
	s.mu.Unlock()
	e.Choice = nil
	writeJSON(w, http.StatusOK, e)
}

func (s *server) batchStopHandler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.batch != nil && s.batch.cancel != nil {
		s.batch.cancel()
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]string{"ok": "1"})
}

func (s *server) batchStatusHandler(w http.ResponseWriter, r *http.Request) {
	j := s.batchSnapshot()
	if j == nil {
		writeJSON(w, http.StatusOK, map[string]any{"rows": []any{}, "done": true})
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func writeFileMkdir(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o644)
}

func (s *server) clientDetect(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"clients": detectLocalClients(r.Context())})
}
