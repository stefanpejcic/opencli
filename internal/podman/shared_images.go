// ##############################################################################
// Script Name: internal/podman/shared_images.go
// Description: Find and remove images in the shared store that no account uses.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 18.12.2026
// Last Modified: 18.12.2026
// Company: openpanel.com
// Copyright (c) openpanel.com
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN
// THE SOFTWARE.
// ##############################################################################

package podman

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"opencli/internal/sh"
)

type storeLayer struct {
	ID     string `json:"id"`
	Parent string `json:"parent"`
	Layer  string `json:"layer"`
}

// storeJSON reads one of podman's json lists, a missing file is an empty list
func storeJSON(f string) ([]storeLayer, error) {
	b, err := os.ReadFile(f)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var l []storeLayer
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("%s: %w", f, err)
	}
	return l, nil
}

// sharedLayers knows which layers each shared image holds and which of them images and containers in the other stores are built on
type sharedLayers struct {
	chain  map[string][]string
	needed map[string]bool
}

func readSharedLayers(store string, others []string) (*sharedLayers, error) {
	s := &sharedLayers{chain: map[string][]string{}, needed: map[string]bool{}}
	parent := map[string]string{}
	for _, f := range []string{"layers.json", "volatile-layers.json"} {
		ls, err := storeJSON(store + "/overlay-layers/" + f)
		if err != nil {
			return nil, err
		}
		for _, l := range ls {
			parent[l.ID] = l.Parent
		}
		for _, o := range others {
			ls, err := storeJSON(o + "/overlay-layers/" + f)
			if err != nil {
				return nil, err
			}
			for _, l := range ls {
				if l.Parent != "" {
					s.needed[l.Parent] = true
				}
			}
		}
	}
	// an image pulled there with every layer already in the shared store has no layer of its own, only its top one named
	for _, o := range others {
		ims, err := storeJSON(o + "/overlay-images/images.json")
		if err != nil {
			return nil, err
		}
		for _, i := range ims {
			s.needed[i.Layer] = true
		}
	}
	ims, err := storeJSON(store + "/overlay-images/images.json")
	if err != nil {
		return nil, err
	}
	for _, i := range ims {
		s.chain[i.ID] = nil
		for l := i.Layer; l != "" && len(s.chain[i.ID]) < 1000; l = parent[l] {
			s.chain[i.ID] = append(s.chain[i.ID], l)
		}
	}
	return s, nil
}

// lastHolder reports whether deleting the image would take away a layer another store needs, no other shared image has it
func (s *sharedLayers) lastHolder(id string) bool {
	held := map[string]bool{}
	for other, ls := range s.chain {
		if other == id {
			continue
		}
		for _, l := range ls {
			held[l] = true
		}
	}
	for _, l := range s.chain[id] {
		if s.needed[l] && !held[l] {
			return true
		}
	}
	return false
}

// SharedImages knows which images in the shared store are still used by root or any account
type SharedImages struct {
	store  string
	used   map[string]bool
	layers *sharedLayers
}

// ReadSharedImages fails when any store can't be read, then it isn't known what's in use and nothing may be deleted
func ReadSharedImages() (*SharedImages, error) {
	homes, _ := filepath.Glob("/home/*/docker-data")
	return readSharedImages(SharedImageStore(), append([]string{"/var/lib/containers/storage"}, homes...))
}

func readSharedImages(store string, others []string) (*SharedImages, error) {
	s := &SharedImages{store: store, used: map[string]bool{}}
	for _, o := range others {
		// volatile-containers.json has the containers started with --rm
		for _, f := range []string{"containers.json", "volatile-containers.json"} {
			f = o + "/overlay-containers/" + f
			b, err := os.ReadFile(f)
			if os.IsNotExist(err) {
				continue
			}
			var arr []struct {
				Image string `json:"image"`
			}
			if err == nil {
				err = json.Unmarshal(b, &arr)
			}
			if err != nil {
				return nil, fmt.Errorf("%s: %w", f, err)
			}
			for _, c := range arr {
				s.used[c.Image] = true
			}
		}
	}
	var err error
	s.layers, err = readSharedLayers(store, others)
	return s, err
}

// InUse is true when a container runs or is stopped on the image, or another store's image or container is built on its layers (a common
// Alpine or Debian base), without them it can't start or be updated
func (s *SharedImages) InUse(id string) bool {
	return s.used[id] || s.layers.lastHolder(id)
}

// Remove uses skopeo with the shared store's own runroot: podman rmi there used root's runroot, which unmounts every running root container's layer so its next restart fails
func (s *SharedImages) Remove(id string) error {
	err := sh.C("skopeo", "delete", "containers-storage:[overlay@"+s.store+"+/run/containers/shared-storage]"+id).Timeout(60 * time.Second).Quiet().Run()
	if err != nil {
		return err
	}
	sh.C("chmod", "-R", "o+rX", s.store).Quiet().Run()
	delete(s.layers.chain, id)
	return nil
}
