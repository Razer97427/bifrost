package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Le faux serveur ne connaît, comme l'interface Web de Deluge 2, que « daemon.get_version ».
func TestDelugeVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&q)
		if q.Params == nil {
			t.Errorf("%s : « params » doit être une liste, pas null", q.Method)
		}
		reply := map[string]any{"id": 1, "error": nil, "result": true}
		switch q.Method {
		case "auth.login", "web.connected":
		case "daemon.get_version":
			reply["result"] = "2.2.0"
		default:
			reply["result"], reply["error"] = nil, map[string]any{"message": "Unknown method", "code": 2}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer srv.Close()

	tc, err := newTorrentClient(ClientConfig{Type: "deluge", URL: srv.URL, Password: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := tc.Test(context.Background()); err != nil || v != "Deluge 2.2.0" {
		t.Fatalf("test du client : %q, %v", v, err)
	}
}

func TestGroupCrossSeeds(t *testing.T) {
	list := []ClientTorrent{
		{Hash: "a", Name: "Rel", Path: "/d/Rel", Progress: 1, Trackers: []string{"tracker.other"}},
		{Hash: "b", Name: "Rel", Path: "/d/Rel", Progress: 1, Trackers: []string{"draupnirr.xyz"}},
		{Hash: "c", Name: "Autre", Path: "/d/Autre", Progress: 0.5},
	}
	out := groupCrossSeeds(list, "https://draupnirr.xyz")
	if len(out) != 2 || out[0].Copies != 2 || !out[0].OnDraupnirr || out[0].Hash != "a" || out[1].OnDraupnirr {
		t.Fatalf("groupement : %+v", out)
	}
	if len(out[0].Hashes) != 2 || out[0].Hashes[1] != "b" {
		t.Fatalf("les infohash des copies fusionnées doivent être conservés : %v", out[0].Hashes)
	}
	if h := magnetTrackers("magnet:?xt=urn:btih:x&tr=https%3A%2F%2Fdraupnirr.xyz%2Fannounce%2Fk&tr=udp%3A%2F%2Ft.example%3A80"); len(h) != 2 || h[0] != "draupnirr.xyz" {
		t.Fatalf("magnet : %v", h)
	}
}

func TestGroupCrossSeedsSameFileElsewhere(t *testing.T) {
	list := []ClientTorrent{
		// La copie cross-seed arrive avant celle de Draupnirr : l'ordre ne doit pas compter.
		{Hash: "a", Name: "Rel.mkv", Size: 100, Path: "/d/cross-seed/C411/Rel.mkv", Progress: 1, Trackers: []string{"tracker.other"}},
		{Hash: "b", Name: "Rel.mkv", Size: 100, Path: "/d/complete/Rel.mkv", Progress: 1, Trackers: []string{"draupnirr.xyz"}},
		{Hash: "c", Name: "Rel.mkv", Size: 101, Path: "/d/autre-taille/Rel.mkv", Progress: 1},
		{Hash: "d", Name: "Autre.mkv", Size: 100, Path: "/d/complete/Autre.mkv", Progress: 1},
	}
	out := groupCrossSeeds(list, "https://draupnirr.xyz")
	if len(out) != 4 {
		t.Fatalf("les lignes ne doivent pas être fusionnées : %+v", out)
	}
	for i, want := range []bool{true, true, false, false} {
		if out[i].OnDraupnirr != want {
			t.Fatalf("ligne %d (%s, %d) : on_draupnirr = %v, attendu %v", i, out[i].Path, out[i].Size, out[i].OnDraupnirr, want)
		}
	}
}

func TestMapPath(t *testing.T) {
	maps := []PathMap{
		{From: "/media/D_Test", To: `D:\Test`},
		{From: "/media/D_Test/Séries", To: `E:\Séries`},
		{From: "/data", To: "/home/moi/downloads/"},
	}
	cases := []struct {
		in       string
		toClient bool
		want     string
	}{
		{"/media/D_Test", true, `D:\Test`},
		{"/media/D_Test/Film (2024)", true, `D:\Test\Film (2024)`},
		{"/media/D_Test/Séries/Show S01", true, `E:\Séries\Show S01`}, // le plus long gagne
		{"/media/D_Test2/Film", true, "/media/D_Test2/Film"},          // pas à une frontière
		{"/data/Film", true, "/home/moi/downloads/Film"},
		{"/ailleurs/Film", true, "/ailleurs/Film"},
		{`D:\Test\Film (2024)`, false, "/media/D_Test/Film (2024)"},
		{`d:\test\Film`, false, "/media/D_Test/Film"}, // Windows : casse ignorée
		{`D:\Test/Film`, false, "/media/D_Test/Film"}, // séparateurs mêlés
		{"/home/moi/downloads/Film", false, "/data/Film"},
		{"/home/moi/Downloads/Film", false, "/home/moi/Downloads/Film"}, // Linux : casse respectée
	}
	for _, c := range cases {
		if got := mapPath(c.in, maps, c.toClient); got != c.want {
			t.Errorf("mapPath(%q, client=%v) = %q, attendu %q", c.in, c.toClient, got, c.want)
		}
	}
}
