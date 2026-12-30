/*
 * Copyright 2021 CloudWeGo Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Package discovery resolver and implements
package discovery

import (
	"reflect"
	"testing"
)

func TestDefaultDiff(t *testing.T) {
	type args struct {
		key  string
		prev Result
		next Result
	}
	tests := []struct {
		name  string
		args  args
		want  Change
		want1 bool
	}{
		{"change", args{"1", Result{
			Cacheable: false,
			Instances: []Instance{
				NewInstance("tcp", "1", 10, nil),
				NewInstance("tcp", "2", 10, nil),
				NewInstance("tcp", "3", 10, nil),
				NewInstance("tcp", "4", 10, nil),
			},
		}, Result{
			Cacheable: true,
			Instances: []Instance{
				NewInstance("tcp", "1", 10, nil),
				NewInstance("tcp", "2", 10, nil),
				NewInstance("tcp", "3", 20, nil),
				NewInstance("tcp", "5", 10, nil),
			},
		}}, Change{
			Result: Result{Instances: []Instance{
				NewInstance("tcp", "1", 10, nil),
				NewInstance("tcp", "2", 10, nil),
				NewInstance("tcp", "3", 20, nil),
				NewInstance("tcp", "5", 10, nil),
			}, CacheKey: "1", Cacheable: true},
			Added:   []Instance{NewInstance("tcp", "5", 10, nil)},
			Updated: []Instance{NewInstance("tcp", "3", 20, nil)},
			Removed: []Instance{NewInstance("tcp", "4", 10, nil)},
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, got1 := DefaultDiff(tt.args.key, tt.args.prev, tt.args.next)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("DefaultDiff() got = %v, want %v", got, tt.want)
			}
			if got1 != tt.want1 {
				t.Errorf("DefaultDiff() got1 = %v, want %v", got1, tt.want1)
			}
		})
	}
}

func TestDefaultDiffTags(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prev   map[string]string
		next   map[string]string
		change bool
	}{
		{name: "changed", prev: map[string]string{"zone": "a"}, next: map[string]string{"zone": "b"}, change: true},
		{name: "added", next: map[string]string{"zone": ""}, change: true},
		{name: "removed", prev: map[string]string{"zone": ""}, change: true},
		{name: "renamed", prev: map[string]string{"zone": ""}, next: map[string]string{"region": ""}, change: true},
		{name: "equal", prev: map[string]string{"zone": "a"}, next: map[string]string{"zone": "a"}},
		{name: "empty", next: map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := Result{Instances: []Instance{NewInstance("tcp", "127.0.0.1:8888", 10, tc.prev)}}
			nextInstance := NewInstance("tcp", "127.0.0.1:8888", 10, tc.next)
			next := Result{Cacheable: true, Instances: []Instance{nextInstance}}
			want := Change{Result: Result{Cacheable: true, CacheKey: "instances", Instances: next.Instances}}
			if tc.change {
				want.Updated = []Instance{nextInstance}
			}
			got, changed := DefaultDiff("instances", prev, next)
			if changed != tc.change || !reflect.DeepEqual(got, want) {
				t.Errorf("DefaultDiff() = %+v, %v; want %+v, %v", got, changed, want, tc.change)
			}
		})
	}
}
