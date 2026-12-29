// ##############################################################################
// Script Name: internal/redis/redis.go
// Description: Targeted Redis cache invalidation for data the OpenPanel UI memoizes, never FLUSHALL or wildcard openpanel_cache_*.
// Usage: imported by command packages
// Author: Stefan Pejcic
// Created: 20.11.2026
// Last Modified: 29.12.2026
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

package redis

import (
	"slices"
	"strings"

	"opencli/internal/sh"
)

const Container = "openpanel_redis"

// Socket is where the panel Redis listens, since 2.0.30 it has no TCP port
const Socket = "/tmp/redis/redis.sock"

// CLI runs redis-cli inside the redis container, over the unix socket
func CLI(args ...string) *sh.Cmd {
	return sh.C("podman", append([]string{"exec", Container, "redis-cli", "-s", Socket}, args...)...)
}

// DropKey deletes exact keys, no-op without keys
func DropKey(keys ...string) {
	if len(keys) == 0 {
		return
	}
	run(append([]string{"DEL"}, keys...))
}

// run sends one command nobody reads the answer of, through the container when the socket can't be used from here
func run(args []string) {
	if c, err := dial(); err == nil {
		_, err = c.do(args...)
		c.c.Close()
		if err == nil {
			return
		}
	}
	CLI(args...).Quiet().Run()
}

// Keys lists the keys that match pattern
func Keys(pattern string) []string {
	if c, err := dial(); err == nil {
		keys, err := c.keys(pattern)
		c.c.Close()
		if err == nil {
			return keys
		}
	}
	out := CLI("--scan", "--pattern", pattern).NoErr().Str()
	var keys []string
	for _, k := range strings.Split(out, "\n") {
		if k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

// DropPattern unlinks the panel cache keys matching each pattern, keep patterns targeted
func DropPattern(patterns ...string) {
	for _, p := range patterns {
		unlink(Keys(p))
	}
}

// unlink sends many keys at once
func unlink(keys []string) {
	for batch := range slices.Chunk(keys, 500) {
		run(append([]string{"UNLINK"}, batch...))
	}
}

// DropUserCache drops the per-user cache, pass the db id and every username it was cached under
func DropUserCache(userID string, usernames ...string) {
	var keys []string
	if userID != "" {
		keys = append(keys, "openpanel_cache_get_user_details_with_plan:"+userID, "openpanel_cache_get_2fa_status_for_user:"+userID)
	}
	for _, u := range usernames {
		if u == "" {
			continue
		}
		keys = append(keys, "openpanel_cache_get_feature_set_on_plan:"+u, "openpanel_cache_query_context_by_username:"+u, "openpanel_cache_get_uid:"+u)
		DropPattern("openpanel_cache_load_user_features:" + u + ":*")
	}
	DropKey(keys...)
}

// DropUserSessions logs a user out everywhere
func DropUserSessions(userID string) {
	if userID == "" {
		return
	}
	unlink(Keys("session:" + userID + ":*"))
}
