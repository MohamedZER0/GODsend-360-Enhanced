package xbox

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

type Inventory struct {
	Drives []Drive `json:"drives"`
	Items  []Item  `json:"items"`
}
type Drive struct {
	Name      string `json:"name"`
	FreeBytes *int64 `json:"freeBytes"`
}

// TitleID and ContentType are directory hints only. LIST cannot attest
// package identity, so leave media and content IDs empty.
type Item struct {
	Drive       string `json:"drive"`
	Path        string `json:"-"`
	Kind        string `json:"kind"`
	TitleID     string `json:"titleId"`
	MediaID     string `json:"mediaId"`
	ContentType string `json:"contentType"`
	ContentID   string `json:"contentId"`
	Size        int64  `json:"size"`
	Partial     bool   `json:"partial"`
}

var drivePattern = regexp.MustCompile(`(?i)^(hdd|usb|usbmu|intmu|mu)[0-9]{0,2}$`)
var hex = regexp.MustCompile(`^[0-9a-fA-F]{8}$`)
var kinds = map[string]string{"00001000": "xbox360-title", "00003000": "xblig", "00004000": "installed-game", "00005000": "xbox-title", "000E0000": "xblig", "00200000": "tv", "00300000": "music-video", "00400000": "game-video", "02000000": "xblig", "00000002": "dlc", "00007000": "god", "00009000": "avatar", "00020000": "picture", "00030000": "theme", "00080000": "demo", "00090000": "video", "000B0000": "update", "000C0000": "trailer", "000D0000": "xbla"}

type listing func(string) ([]entry, error)

func discover(list listing) (Inventory, error) {
	v := Inventory{Drives: []Drive{}, Items: []Item{}}
	root, err := list("/")
	if err != nil {
		return Inventory{}, err
	}
	for _, d := range root {
		if !d.Dir || !drivePattern.MatchString(d.Name) {
			continue
		}
		v.Drives = append(v.Drives, Drive{Name: d.Name})
		entries, err := list("/" + d.Name)
		if err != nil {
			return Inventory{}, err
		}
		for _, e := range entries {
			if !e.Dir && strings.EqualFold(e.Name, "Content") {
				return Inventory{}, errOffline
			}
			if !e.Dir {
				continue
			}
			switch strings.ToLower(e.Name) {
			case "content":
				err = v.content(list, d.Name, e.Name)
			case "games":
				err = v.games(list, d.Name, e.Name)
			}
			if err != nil {
				return Inventory{}, err
			}
		}
	}
	return v, nil
}
func (v *Inventory) games(list listing, drive, dir string) error {
	base := "/" + drive + "/" + dir
	games, err := list(base)
	if err != nil {
		return err
	}
	for _, g := range games {
		if !g.Dir {
			continue
		}
		files, err := list(base + "/" + g.Name)
		if err != nil {
			return err
		}
		for _, file := range files {
			if !file.Dir && strings.EqualFold(file.Name, "default.xex") {
				v.Items = append(v.Items, Item{Drive: drive, Path: dir + "/" + g.Name + "/" + file.Name, Kind: "xex", Size: file.Size, Partial: file.Size == 0})
			}
		}
	}
	return nil
}
func (v *Inventory) content(list listing, drive, dir string) error {
	base := "/" + drive + "/"
	users, err := list(base + dir)
	if err != nil {
		return err
	}
	for _, u := range users {
		if !u.Dir && u.Name == "0000000000000000" {
			return errOffline
		}
		if !u.Dir || u.Name != "0000000000000000" {
			continue
		}
		titles, err := list(base + dir + "/" + u.Name)
		if err != nil {
			return err
		}
		for _, t := range titles {
			if !t.Dir && hex.MatchString(t.Name) {
				return errOffline
			}
			if !t.Dir || !hex.MatchString(t.Name) {
				continue
			}
			folder := dir + "/" + u.Name + "/" + t.Name
			types, err := list(base + folder)
			if err != nil {
				return err
			}
			for _, ct := range types {
				key := strings.ToUpper(ct.Name)
				if !ct.Dir && hex.MatchString(key) {
					return errOffline
				}
				if !ct.Dir || !hex.MatchString(key) || key == "00000001" || key == "00010000" || key == "00060000" {
					continue
				}
				kind := kinds[key]
				if kind == "" {
					kind = "unknown"
				}
				err = v.packages(list, Item{Drive: drive, Path: folder + "/" + ct.Name + "/", Kind: kind, TitleID: strings.ToUpper(t.Name), ContentType: key})
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func (v *Inventory) packages(list listing, template Item) error {
	base := "/" + template.Drive + "/" + template.Path
	entries, err := list(strings.TrimSuffix(base, "/"))
	if err != nil {
		return err
	}
	headers := map[string]entry{}
	data := map[string]string{}
	for _, e := range entries {
		key := strings.ToLower(e.Name)
		if !e.Dir && template.Kind == "god" && strings.HasSuffix(key, ".data") {
			return errOffline
		}
		if e.Dir && template.Kind == "god" && strings.HasSuffix(key, ".data") {
			data[strings.TrimSuffix(key, ".data")] = e.Name
		} else {
			headers[key] = e
		}
	}
	for k, dir := range data {
		if _, ok := headers[k]; !ok {
			headers[k] = entry{Name: dir[:len(dir)-5]}
		}
	}
	for k, h := range headers {
		i := template
		i.Path += h.Name
		i.Size = h.Size
		i.Partial = h.Dir || h.Size == 0
		if i.Kind == "god" {
			dir, ok := data[k]
			if !ok {
				i.Partial = true
			} else {
				segs, err := list(base + dir)
				if err != nil {
					return err
				}
				numbers := map[string]bool{}
				for _, seg := range segs {
					numbers[strings.ToLower(seg.Name)] = true
					i.Size += seg.Size
					i.Partial = i.Partial || seg.Dir || seg.Size == 0
				}
				i.Partial = i.Partial || len(segs) == 0
				for n := range segs {
					if !numbers[fmt.Sprintf("data%04d", n)] {
						i.Partial = true
					}
				}
			}
		}
		v.Items = append(v.Items, i)
	}
	return nil
}

// AVBL is optional. Only a bare decimal byte count is unambiguous.
func (f *session) capacity(v *Inventory) error {
	for n, d := range v.Drives {
		code, line := f.reply("AVBL /" + d.Name)
		if code == 0 {
			return nil
		}
		if code == 213 {
			free, err := strconv.ParseInt(strings.TrimSpace(line[4:]), 10, 64)
			if err == nil && free >= 0 {
				v.Drives[n].FreeBytes = &free
			}
		}
	}
	return nil
}
