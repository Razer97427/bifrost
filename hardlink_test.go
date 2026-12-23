package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"os"
	"path/filepath"
	"testing"
)

// linkFixture : un .torrent « Release/{film.mkv,info.nfo} » et les mêmes
// données sur le disque sous d'autres noms.
func linkFixture(t *testing.T, name string) (raw []byte, tor *Torrent, content, links string) {
	t.Helper()
	dir := t.TempDir()
	content, links = filepath.Join(dir, "Autre.Nom"), filepath.Join(dir, "cross-seed")
	movie, nfo := bytes.Repeat([]byte("abcdefgh"), 5000), []byte("fiche")
	if err := os.Mkdir(content, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(content, "video.mkv"), movie, 0o644)
	os.WriteFile(filepath.Join(content, "lisezmoi.nfo"), nfo, 0o644)
	all := append(append([]byte{}, movie...), nfo...)
	var pieces []byte
	for i := 0; i < len(all); i += 16384 {
		s := sha1.Sum(all[i:min(i+16384, len(all))])
		pieces = append(pieces, s[:]...)
	}
	var buf bytes.Buffer
	if err := bencode(&buf, map[string]any{"info": map[string]any{
		"name": name, "piece length": int64(16384), "pieces": string(pieces),
		"files": []any{
			map[string]any{"length": int64(len(movie)), "path": []any{"film.mkv"}},
			map[string]any{"length": int64(len(nfo)), "path": []any{"info.nfo"}},
		},
	}}); err != nil {
		t.Fatal(err)
	}
	tor, err := parseTorrent(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), tor, content, links
}

func TestLinkLayoutCreatesHardlinks(t *testing.T) {
	raw, tor, content, links := linkFixture(t, "Release")
	undo, err := linkLayout(context.Background(), raw, tor, content, links)
	if err != nil {
		t.Fatal(err)
	}
	if missing := checkFiles(links, tor); len(missing) > 0 {
		t.Fatalf("arborescence incomplète : %v", missing)
	}
	a, _ := os.Stat(filepath.Join(content, "video.mkv"))
	b, _ := os.Stat(filepath.Join(links, "Release", "film.mkv"))
	if !os.SameFile(a, b) {
		t.Fatal("ce n'est pas un hardlink")
	}
	// Rejouer sur les mêmes liens ne gêne pas.
	if _, err := linkLayout(context.Background(), raw, tor, content, links); err != nil {
		t.Fatal(err)
	}
	undo()
	if _, err := os.Stat(links); !os.IsNotExist(err) {
		t.Fatal("undo devait retirer ce qui a été créé")
	}
	if _, err := os.Stat(filepath.Join(content, "video.mkv")); err != nil {
		t.Fatal("l'original doit rester")
	}
}

func TestLinkLayoutRefusals(t *testing.T) {
	raw, tor, content, links := linkFixture(t, "Release")
	movie := filepath.Join(content, "video.mkv")

	// Même taille, contenu différent : rien n'est créé.
	os.WriteFile(movie, bytes.Repeat([]byte("ABCDEFGH"), 5000), 0o644)
	if _, err := linkLayout(context.Background(), raw, tor, content, links); err == nil {
		t.Fatal("contenu différent accepté")
	}
	if _, err := os.Stat(links); !os.IsNotExist(err) {
		t.Fatal("rien ne devait être créé")
	}
	os.WriteFile(movie, bytes.Repeat([]byte("abcdefgh"), 5000), 0o644)

	// Un fichier étranger occupe déjà la place : il n'est pas écrasé.
	os.MkdirAll(filepath.Join(links, "Release"), 0o755)
	other := filepath.Join(links, "Release", "info.nfo")
	os.WriteFile(other, []byte("autre"), 0o644)
	if _, err := linkLayout(context.Background(), raw, tor, content, links); err == nil {
		t.Fatal("fichier existant écrasé")
	}
	if got, _ := os.ReadFile(other); string(got) != "autre" {
		t.Fatal("fichier existant modifié")
	}
	if _, err := os.Stat(filepath.Join(links, "Release", "film.mkv")); !os.IsNotExist(err) {
		t.Fatal("le lien déjà posé devait être retiré")
	}

	// Un nom de torrent qui sort du dossier.
	raw, tor, content, links = linkFixture(t, "..")
	if _, err := linkLayout(context.Background(), raw, tor, content, links); err == nil {
		t.Fatal("nom « .. » accepté")
	}
}
