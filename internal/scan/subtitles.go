package scan

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Sidecar is a subtitle file found beside a video and named after it:
// <stem>.srt, or <stem>.<tokens>.srt with dot separated tokens such as
// Movie.en.forced.srt. It lives on the index Entry only: the worker never
// uploads a sidecar name or path to the cloud.
type Sidecar struct {
	// RawRel is the path below the folder root as the filesystem returned
	// it, slash separated, like Item.RawRel.
	RawRel string
	// Language is a lowercase 2 or 3 letter token, empty when the name has
	// none.
	Language string
	// Title is the tokens that are neither a language nor a flag, joined by
	// spaces; without any it is the extension in upper case, e.g. "SRT".
	// It is never empty.
	Title           string
	Forced          bool
	Default         bool
	HearingImpaired bool
}

// rememberSidecar files the subtitle at file under its directory relative
// to root, slash separated, for attachSidecars.
func rememberSidecar(sidecars map[string][]string, root, file string) error {
	rel, err := filepath.Rel(root, file)
	if err != nil {
		return fmt.Errorf("relative path of %s: %w", file, err)
	}

	dir, name := path.Split(filepath.ToSlash(rel))
	dir = strings.TrimSuffix(dir, "/")
	sidecars[dir] = append(sidecars[dir], name)

	return nil
}

// attachSidecars gives every collected subtitle file to the video in its
// directory whose stem it starts with, followed by a dot. When several
// stems match (Movie and Movie.Extended for Movie.Extended.tr.srt), the
// longest wins. A file that matches no video is dropped.
func attachSidecars(items []Item, sidecars map[string][]string) {
	videos := map[string][]int{}

	for i, item := range items {
		dir, _ := path.Split(item.RawRel)
		dir = strings.TrimSuffix(dir, "/")
		videos[dir] = append(videos[dir], i)
	}

	for dir, names := range sidecars {
		for _, name := range names {
			owner, stem := -1, ""

			for _, i := range videos[dir] {
				candidate := videoStem(items[i].RawRel)
				if strings.HasPrefix(name, candidate+".") && len(candidate) > len(stem) {
					owner, stem = i, candidate
				}
			}

			if owner >= 0 {
				items[owner].Subtitles = append(items[owner].Subtitles, parseSidecar(stem, name, path.Join(dir, name)))
			}
		}
	}
}

// videoStem is the video's file name without its directory and extension.
func videoStem(rawRel string) string {
	name := path.Base(rawRel)

	return strings.TrimSuffix(name, path.Ext(name))
}

// parseSidecar reads the tokens between "<stem>." and the extension of
// name: forced or foreign, default, sdh or cc set a flag, the first 2 or 3
// letter token is the language, and the rest make up the title. hi is the
// language (Hindi) when no other token is one, else the hearing impaired
// flag, so Movie.hi.srt and Movie.en.hi.srt both read as meant.
func parseSidecar(stem, name, rawRel string) Sidecar {
	ext := path.Ext(name)
	sidecar := Sidecar{RawRel: rawRel}
	tokens := strings.Split(strings.TrimPrefix(strings.TrimSuffix(name, ext), stem), ".")
	hindi := !slices.ContainsFunc(tokens, func(token string) bool {
		lower := strings.ToLower(token)

		return lower != "hi" && !isFlagToken(lower) && isLanguageToken(lower)
	})

	var title []string

	for _, token := range tokens {
		switch lower := strings.ToLower(token); {
		case token == "":
			continue
		case lower == "forced" || lower == "foreign":
			sidecar.Forced = true
		case lower == "default":
			sidecar.Default = true
		case lower == "sdh" || lower == "cc" || (lower == "hi" && !hindi):
			sidecar.HearingImpaired = true
		case sidecar.Language == "" && isLanguageToken(lower):
			sidecar.Language = lower
		default:
			title = append(title, token)
		}
	}

	sidecar.Title = strings.Join(title, " ")
	if sidecar.Title == "" {
		sidecar.Title = strings.ToUpper(strings.TrimPrefix(ext, "."))
	}

	return sidecar
}

// isFlagToken reports whether the lowercase token is a flag that is never a
// language, though some are 2 or 3 letters long.
func isFlagToken(token string) bool {
	switch token {
	case "forced", "foreign", "default", "sdh", "cc":
		return true
	default:
		return false
	}
}

// isLanguageToken reports whether token is 2 or 3 lowercase ASCII letters.
func isLanguageToken(token string) bool {
	if len(token) < 2 || len(token) > 3 {
		return false
	}

	for _, letter := range token {
		if letter < 'a' || letter > 'z' {
			return false
		}
	}

	return true
}
