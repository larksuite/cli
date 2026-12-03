// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

package registry

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMindnotesImageDimensionsSnapshot(t *testing.T) {
	snapshot, err := OpenSnapshot()
	require.NoError(t, err)
	catalog := snapshot.Catalog()
	for _, name := range []string{"create", "list"} {
		t.Run(name, func(t *testing.T) {
			target, err := catalog.Resolve([]string{"mindnotes", "nodes", name})
			require.NoError(t, err)
			require.NotNil(t, target.Method)
			method := target.Method.Method
			body := method.RequestBody
			if name == "list" {
				body = method.ResponseBody
			}
			nodes, ok := body["nodes"]
			require.True(t, ok)
			images, ok := nodes.Properties["images"]
			require.True(t, ok)
			assert.Equal(t, "array", images.Type)
			token, ok := images.Properties["token"]
			require.True(t, ok)
			assert.True(t, token.Required)
			for _, dimension := range []struct {
				name    string
				example string
			}{{"width", "1200"}, {"height", "800"}} {
				field, ok := images.Properties[dimension.name]
				require.True(t, ok, dimension.name)
				assert.Equal(t, "number", field.Type)
				assert.False(t, field.Required)
				assert.Equal(t, "0", field.Min)
				assert.Equal(t, "132070", field.Max)
				assert.Equal(t, dimension.example, field.Example)
				assert.IsType(t, float64(0), field.CoercedExample())
			}
		})
	}
}
