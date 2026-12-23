package main

// Cross-seed quand les noms diffèrent : le contenu est bien sur le disque,
// mais pas sous les noms du .torrent. On le vérifie morceau par morceau, puis
// on crée des hardlinks sous les bons noms dans un dossier à part. Les fichiers
// d'origine ne sont ni renommés ni modifiés.

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type diskFile struct {
	path string
	size int64
}

// linkLayout crée sous linkDir l'arborescence du .torrent avec les fichiers de
// contentPath. Rien n'est créé tant que toutes les empreintes ne correspondent
// pas. undo retire uniquement ce que cet appel a créé.
func linkLayout(ctx context.Context, raw []byte, t *Torrent, contentPath, linkDir string) (undo func(), err error) {
	if !filepath.IsAbs(linkDir) {
		return nil, errors.New("le dossier des hardlinks doit être un chemin absolu")
	}
	root, err := bdecode(raw)
	if err != nil {
		return nil, err
	}
	info, ok := root["info"].(map[string]any)
	if !ok {
		return nil, errors.New("torrent sans info-dict")
	}
	_, multi := info["files"]
	pieceLen, _ := info["piece length"].(int64)
	hashes := str(info["pieces"])
	// Les noms viennent du .torrent : aucun ne doit sortir de linkDir.
	if !filepath.IsLocal(t.Name) || t.Name == "." || strings.ContainsAny(t.Name, `/\`) {
		return nil, fmt.Errorf("nom de torrent refusé : %q", t.Name)
	}
	for _, f := range t.Files {
		if p := filepath.FromSlash(f.Path); !filepath.IsLocal(p) || p == "." {
			return nil, fmt.Errorf("chemin refusé dans le torrent : %q", f.Path)
		}
	}

	sources, err := matchBySize(t, contentPath)
	if err != nil {
		return nil, err
	}
	if err := verifyPieces(ctx, sources, pieceLen, hashes); err != nil {
		return nil, err
	}

	var created []string
	undo = func() {
		for i := len(created) - 1; i >= 0; i-- {
			os.Remove(created[i]) // un dossier non vide reste en place
		}
	}
	// mkdir : comme MkdirAll, en retenant les dossiers réellement créés.
	var mkdir func(string) error
	mkdir = func(dir string) error {
		if st, err := os.Stat(dir); err == nil {
			if !st.IsDir() {
				return fmt.Errorf("%s n'est pas un dossier", dir)
			}
			return nil
		}
		if parent := filepath.Dir(dir); parent != dir {
			if err := mkdir(parent); err != nil {
				return err
			}
		}
		if err := os.Mkdir(dir, 0o775); err != nil {
			return err
		}
		created = append(created, dir)
		return nil
	}
	for i, f := range t.Files {
		dst := filepath.Join(linkDir, t.Name)
		if multi {
			dst = filepath.Join(dst, filepath.FromSlash(f.Path))
		}
		if err := mkdir(filepath.Dir(dst)); err != nil {
			undo()
			return nil, err
		}
		if have, err := os.Lstat(dst); err == nil {
			want, werr := os.Stat(sources[i].path)
			if werr == nil && os.SameFile(have, want) {
				continue
			}
			undo()
			return nil, fmt.Errorf("%s existe déjà avec un autre contenu : rien n'est écrasé", dst)
		}
		if err := os.Link(sources[i].path, dst); err != nil {
			undo()
			return nil, fmt.Errorf("hardlink impossible (le dossier doit être sur le même volume et le même montage que les données, en écriture) : %w", err)
		}
		created = append(created, dst)
	}
	return undo, nil
}

// matchBySize associe chaque fichier du torrent à un fichier du disque de même
// taille exacte ; le nom puis l'extension départagent. Dans le doute, refus.
func matchBySize(t *Torrent, contentPath string) ([]diskFile, error) {
	var disk []diskFile
	err := filepath.WalkDir(contentPath, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		disk = append(disk, diskFile{p, st.Size()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	used := make([]bool, len(disk))
	out := make([]diskFile, len(t.Files))
	for i, f := range t.Files {
		var found []int
		for j, d := range disk {
			if !used[j] && d.size == f.Size {
				found = append(found, j)
			}
		}
		for _, same := range []func(string) bool{
			func(p string) bool { return filepath.Base(p) == filepath.Base(filepath.FromSlash(f.Path)) },
			func(p string) bool { return strings.EqualFold(filepath.Ext(p), filepath.Ext(f.Path)) },
		} {
			if len(found) < 2 {
				break
			}
			var kept []int
			for _, j := range found {
				if same(disk[j].path) {
					kept = append(kept, j)
				}
			}
			if len(kept) > 0 {
				found = kept
			}
		}
		switch len(found) {
		case 0:
			return nil, fmt.Errorf("aucun fichier de %d octets pour %s", f.Size, f.Path)
		case 1:
			used[found[0]], out[i] = true, disk[found[0]]
		default:
			return nil, fmt.Errorf("plusieurs fichiers de %d octets pour %s : choix impossible", f.Size, f.Path)
		}
	}
	return out, nil
}

// verifyPieces relit les fichiers dans l'ordre du torrent et compare chaque
// morceau. Indispensable : un hardlink partage les données, un client qui
// « réparerait » un morceau faux abîmerait le fichier d'origine.
func verifyPieces(ctx context.Context, files []diskFile, pieceLen int64, hashes string) error {
	var total int64
	for _, f := range files {
		total += f.size
	}
	if pieceLen <= 0 || pieceLen > 1<<28 || len(hashes)%sha1.Size != 0 || int64(len(hashes)/sha1.Size) != (total+pieceLen-1)/pieceLen {
		return errors.New("torrent incohérent : morceaux et tailles ne concordent pas")
	}
	buf := make([]byte, pieceLen)
	filled, piece := 0, 0
	check := func() error {
		sum := sha1.Sum(buf[:filled])
		if string(sum[:]) != hashes[piece*sha1.Size:(piece+1)*sha1.Size] {
			return fmt.Errorf("contenu différent (morceau %d sur %d) : ce n'est pas la même release", piece+1, len(hashes)/sha1.Size)
		}
		filled, piece = 0, piece+1
		return nil
	}
	for _, f := range files {
		fh, err := os.Open(f.path)
		if err != nil {
			return err
		}
		for {
			if err := ctx.Err(); err != nil {
				fh.Close()
				return err
			}
			n, err := io.ReadFull(fh, buf[filled:])
			filled += n
			if filled == len(buf) {
				if cerr := check(); cerr != nil {
					fh.Close()
					return cerr
				}
			}
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			if err != nil {
				fh.Close()
				return err
			}
		}
		fh.Close()
	}
	if filled > 0 {
		return check()
	}
	return nil
}
