/*
Copyright 2026 The Katalyst Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package resctrl

// schemataHandler translates between the public group settings and one kernel
// schemata format. Format must be deterministic for readback and rollback.
type schemataHandler interface {
	Parse(raw string) (Group, error)
	Validate(settings SchemaGroup) error
	Build(root Group, settings SchemaGroup) Group
	Format(group Group) string
}

type schemataHandlers []schemataHandler

// Add support for another kernel layout here. Each handler must recognize
// its own resources and reject incomplete or unsupported schemata.
var supportedSchemata = schemataHandlers{mpamSchemata{}}

// forRequest rejects invalid batches before touching the host. All settings
// in a batch must be understood by the same handler.
func (handlers schemataHandlers) forRequest(limits map[string]SchemaGroup) (schemataHandlers, error) {
	if len(limits) == 0 {
		return handlers, nil
	}
	var candidates schemataHandlers
	for _, handler := range handlers {
		valid := true
		for _, limit := range limits {
			if handler.Validate(limit) != nil {
				valid = false
				break
			}
		}
		if valid {
			candidates = append(candidates, handler)
		}
	}
	if len(candidates) == 0 {
		return nil, ErrInvalid
	}
	return candidates, nil
}

// detect selects a handler from the mounted filesystem's root schemata.
// Use that handler for all groups, including readback and rollback.
func (handlers schemataHandlers) detect(raw string) (schemataHandler, Group, error) {
	for _, handler := range handlers {
		root, err := handler.Parse(raw)
		if err == nil {
			return handler, root, nil
		}
	}
	return nil, Group{}, ErrUnsupported
}
