// Copyright 2024 Dolthub, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tree

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/dolthub/go-mysql-server/sql/expression"
	"github.com/dolthub/go-mysql-server/sql/expression/function/json"

	"github.com/dolthub/go-mysql-server/sql"
	"github.com/dolthub/go-mysql-server/sql/expression/function/json/jsontests"
	"github.com/dolthub/go-mysql-server/sql/types"
	typetests "github.com/dolthub/go-mysql-server/sql/types/jsontests"
	"github.com/stretchr/testify/require"
)

// newIndexedJsonDocumentFromValue creates an IndexedJsonDocument from a provided value.
func newIndexedJsonDocumentFromValue(t *testing.T, ctx context.Context, ns NodeStore, v interface{}) IndexedJsonDocument {
	doc, _, err := types.JSON.Convert(ctx, v)
	require.NoError(t, err)
	root, err := SerializeJsonToAddr(ctx, ns, doc.(sql.JSONWrapper))
	require.NoError(t, err)
	return NewIndexedJsonDocument(root, ns)
}

// createLargeDocumentForTesting creates a JSON document large enough to be split across multiple chunks.
// This is useful for testing mutation operations in large documents.
// Every different possible jsonPathType appears on a chunk boundary, for better test coverage:
// chunk 0 key: $[6].children[2].children[0].number(endOfValue)
// chunk 2 key: $[7].children[5].children[4].children[2].children(arrayInitialElement)
// chunk 5 key: $[8].children[6].children[4].children[3].children[0](startOfValue)
// chunk 8 key: $[8].children[7].children[6].children[5].children[3].children[2].children[1](objectInitialElement)
func createLargeDocumentForTesting(t *testing.T, ctx *sql.Context, ns NodeStore) IndexedJsonDocument {
	leafDoc := make(map[string]interface{})
	leafDoc["number"] = float64(1.0)
	leafDoc["string"] = "dolt"
	docExpression, err := json.NewJSONArray(ctx, expression.NewLiteral(newIndexedJsonDocumentFromValue(t, ctx, ns, leafDoc), types.JSON))
	require.NoError(t, err)

	for level := 0; level < 8; level++ {
		childObjectExpression, err := json.NewJSONObject(ctx, expression.NewLiteral("children", types.Text), docExpression)
		require.NoError(t, err)
		docExpression, err = json.NewJSONArrayAppend(ctx, docExpression, expression.NewLiteral("$", types.Text), childObjectExpression)
		require.NoError(t, err)
	}
	doc, err := docExpression.Eval(ctx, nil)
	require.NoError(t, err)
	return newIndexedJsonDocumentFromValue(t, ctx, ns, doc)
}

var jsonPathTypeNames = []string{
	"startOfValue",
	"objectInitialElement",
	"arrayInitialElement",
	"endOfValue",
}

type chunkBoundary struct {
	path     string
	chunkId  int
	pathType jsonPathType
}

var largeDocumentChunkBoundaries = []chunkBoundary{
	{
		chunkId:  0,
		path:     "$[6].children[2].children[0].number",
		pathType: endOfValue,
	},
	{
		chunkId:  2,
		path:     "$[7].children[5].children[4].children[2].children",
		pathType: arrayInitialElement,
	},
	{
		chunkId:  5,
		path:     "$[8].children[6].children[4].children[3].children[0]",
		pathType: startOfValue,
	},
	{
		chunkId:  8,
		path:     "$[8].children[7].children[6].children[5].children[3].children[2].children[1]",
		pathType: objectInitialElement,
	},
}

func jsonLocationFromMySqlPath(t *testing.T, path string, pathType jsonPathType) jsonLocation {
	result, err := jsonPathElementsFromMySQLJsonPath([]byte(path))
	require.NoError(t, err)
	result.setScannerState(pathType)
	return result
}

// TestIndexedJsonDocument_ValidateChunks asserts that the values defined largeDocumentChunkBoundaries are accurate,
// so they can be used in other tests.
func TestIndexedJsonDocument_ValidateChunks(t *testing.T) {
	ctx := sql.NewEmptyContext()
	ns := NewTestNodeStore()
	largeDoc := createLargeDocumentForTesting(t, ctx, ns)
	for _, boundary := range largeDocumentChunkBoundaries {
		t.Run(fmt.Sprintf("validate %v at chunk %v", jsonPathTypeNames[boundary.pathType], boundary.chunkId), func(t *testing.T) {
			expectedKey := jsonLocationFromMySqlPath(t, boundary.path, boundary.pathType)
			actualKey := jsonLocationKey(largeDoc.m.Root.GetKey(boundary.chunkId))
			require.Equal(t, expectedKey.key, actualKey)
		})
	}
}

func TestIndexedJsonDocument_Insert(t *testing.T) {
	ctx := sql.NewEmptyContext()
	ns := NewTestNodeStore()
	convertToIndexedJsonDocument := func(t *testing.T, s interface{}) interface{} {
		return newIndexedJsonDocumentFromValue(t, ctx, ns, s)
	}

	testCases := jsontests.JsonInsertTestCases(t, convertToIndexedJsonDocument)
	jsontests.RunJsonTests(t, testCases)

	t.Run("large document inserts", func(t *testing.T) {

		largeDoc := createLargeDocumentForTesting(t, ctx, ns)

		// Generate a value large enough that, if it's inserted, will guarantee a change in chunk boundaries.
		valueToInsert, err := largeDoc.Lookup(ctx, "$[6]")
		require.NoError(t, err)

		for _, chunkBoundary := range largeDocumentChunkBoundaries {
			t.Run(jsonPathTypeNames[chunkBoundary.pathType], func(t *testing.T) {
				// Compute a location right before the chunk boundary, and insert a large value into it.
				insertionPoint := chunkBoundary.path[:strings.LastIndex(chunkBoundary.path, ".")]
				insertionPoint = fmt.Sprint(insertionPoint, ".a")
				newDoc, changed, err := largeDoc.Insert(ctx, insertionPoint, valueToInsert)
				require.NoError(t, err)
				require.True(t, changed)

				// test that the chunk boundary was moved as a result of the insert.
				newBoundary := []byte(largeDoc.m.Root.GetKey(chunkBoundary.chunkId))
				previousBoundary := jsonLocationFromMySqlPath(t, chunkBoundary.path, chunkBoundary.pathType)
				require.NotEqual(t, newBoundary, previousBoundary)

				// test that new value is valid by converting it to interface{}
				v, err := newDoc.ToInterface(ctx)
				require.NoError(t, err)
				newJsonDocument := types.JSONDocument{Val: v}

				// test that the JSONDocument compares equal to the IndexedJSONDocument
				cmp, err := types.JSON.Compare(ctx, newDoc, newJsonDocument)
				require.NoError(t, err)
				require.Equal(t, cmp, 0)

				// extract the inserted value and confirm it's equal to the original inserted value.
				result, err := newJsonDocument.Lookup(ctx, insertionPoint)
				require.NoError(t, err)
				require.NotNil(t, result)

				cmp, err = types.JSON.Compare(ctx, valueToInsert, result)
				require.NoError(t, err)
				require.Equal(t, cmp, 0)
			})
		}
	})

}

func TestIndexedJsonDocument_Remove(t *testing.T) {
	ctx := sql.NewEmptyContext()
	ns := NewTestNodeStore()
	convertToIndexedJsonDocument := func(t *testing.T, s interface{}) interface{} {
		return newIndexedJsonDocumentFromValue(t, ctx, ns, s)
	}

	testCases := jsontests.JsonRemoveTestCases(t, convertToIndexedJsonDocument)
	jsontests.RunJsonTests(t, testCases)

	t.Run("large document removals", func(t *testing.T) {

		largeDoc := createLargeDocumentForTesting(t, ctx, ns)

		for _, chunkBoundary := range largeDocumentChunkBoundaries {
			t.Run(jsonPathTypeNames[chunkBoundary.pathType], func(t *testing.T) {
				// For each tested chunk boundary, get the path to the object containing that crosses that boundary, and remove it.
				removalPointString := chunkBoundary.path[:strings.LastIndex(chunkBoundary.path, ".")]

				removalPointLocation, err := jsonPathElementsFromMySQLJsonPath([]byte(removalPointString))
				require.NoError(t, err)

				// Test that the value exists prior to removal
				result, err := largeDoc.Lookup(ctx, removalPointString)
				require.NoError(t, err)
				require.NotNil(t, result)

				newDoc, changed, err := largeDoc.Remove(ctx, removalPointString)
				require.NoError(t, err)
				require.True(t, changed)

				// test that new value is valid by calling ToInterface
				v, err := newDoc.ToInterface(ctx)
				require.NoError(t, err)

				// If the removed value was an object key, check that the key no longer exists.
				// If the removed value was an array element, check that the parent array has shrunk.
				if removalPointLocation.getLastPathElement().isArrayIndex {
					// Check that the parent array has shrunk.
					arrayIndex := int(removalPointLocation.getLastPathElement().getArrayIndex())
					parentLocation := removalPointLocation.Clone()
					parentLocation.pop()

					getParentArray := func(doc IndexedJsonDocument) []interface{} {
						arrayWrapper, err := doc.lookupByLocation(ctx, parentLocation)
						require.NoError(t, err)
						arrayInterface, err := arrayWrapper.ToInterface(ctx)
						require.NoError(t, err)
						require.IsType(t, []interface{}{}, arrayInterface)
						return arrayInterface.([]interface{})
					}

					oldArray := getParentArray(largeDoc)
					newArray := getParentArray(newDoc.(IndexedJsonDocument))

					oldArray = slices.Delete(oldArray, arrayIndex, arrayIndex+1)

					require.Equal(t, oldArray, newArray)
				} else {
					// Check that the key no longer exists.
					newJsonDocument := types.JSONDocument{Val: v}
					result, err = newJsonDocument.Lookup(ctx, removalPointString)
					require.NoError(t, err)
					require.Nil(t, result)
				}
			})
		}
	})
}

func TestIndexedJsonDocument_Extract(t *testing.T) {
	ctx := context.Background()
	ns := NewTestNodeStore()
	convertToIndexedJsonDocument := func(t *testing.T, s interface{}) interface{} {
		return newIndexedJsonDocumentFromValue(t, ctx, ns, s)
	}

	testCases := jsontests.JsonExtractTestCases(t, convertToIndexedJsonDocument)
	jsontests.RunJsonTests(t, testCases)
}

func TestIndexedJsonDocument_Replace(t *testing.T) {
	ctx := context.Background()
	ns := NewTestNodeStore()
	convertToIndexedJsonDocument := func(t *testing.T, s interface{}) interface{} {
		return newIndexedJsonDocumentFromValue(t, ctx, ns, s)
	}

	testCases := jsontests.JsonReplaceTestCases(t, convertToIndexedJsonDocument)
	jsontests.RunJsonTests(t, testCases)
}

func TestIndexedJsonDocument_Set(t *testing.T) {
	ctx := context.Background()
	ns := NewTestNodeStore()
	convertToIndexedJsonDocument := func(t *testing.T, s interface{}) interface{} {
		return newIndexedJsonDocumentFromValue(t, ctx, ns, s)
	}

	testCases := jsontests.JsonSetTestCases(t, convertToIndexedJsonDocument)
	jsontests.RunJsonTests(t, testCases)
}

func TestIndexedJsonDocument_Value(t *testing.T) {
	ctx := context.Background()
	ns := NewTestNodeStore()
	convertToIndexedJsonDocument := func(t *testing.T, s interface{}) interface{} {
		return newIndexedJsonDocumentFromValue(t, ctx, ns, s)
	}

	jsontests.RunJsonValueTests(t, convertToIndexedJsonDocument)
}

func TestIndexedJsonDocument_ContainsPath(t *testing.T) {
	ctx := context.Background()
	ns := NewTestNodeStore()
	convertToIndexedJsonDocument := func(t *testing.T, s interface{}) interface{} {
		return newIndexedJsonDocumentFromValue(t, ctx, ns, s)
	}

	testCases := jsontests.JsonContainsPathTestCases(t, convertToIndexedJsonDocument)
	jsontests.RunJsonTests(t, testCases)
}

func TestJsonCompare(t *testing.T) {
	ctx := sql.NewEmptyContext()
	ns := NewTestNodeStore()
	convertToIndexedJsonDocument := func(t *testing.T, left, right interface{}) (interface{}, interface{}) {
		if left != nil {
			left = newIndexedJsonDocumentFromValue(t, ctx, ns, left)
		}
		if right != nil {
			right = newIndexedJsonDocumentFromValue(t, ctx, ns, right)
		}
		return left, right
	}
	convertOnlyLeftToIndexedJsonDocument := func(t *testing.T, left, right interface{}) (interface{}, interface{}) {
		if left != nil {
			left = newIndexedJsonDocumentFromValue(t, ctx, ns, left)
		}
		if right != nil {
			rightJSON, inRange, err := types.JSON.Convert(ctx, right)
			require.NoError(t, err)
			require.True(t, inRange == sql.InRange)
			rightInterface, err := rightJSON.(sql.JSONWrapper).ToInterface(ctx)
			require.NoError(t, err)
			right = types.JSONDocument{Val: rightInterface}
		}
		return left, right
	}
	convertOnlyRightToIndexedJsonDocument := func(t *testing.T, left, right interface{}) (interface{}, interface{}) {
		right, left = convertOnlyLeftToIndexedJsonDocument(t, right, left)
		return left, right
	}

	t.Run("small documents", func(t *testing.T) {
		tests := append(typetests.JsonCompareTests, typetests.JsonCompareNullsTests...)
		t.Run("compare two indexed json documents", func(t *testing.T) {
			typetests.RunJsonCompareTests(t, tests, convertToIndexedJsonDocument)
		})
		t.Run("compare indexed json document with non-indexed", func(t *testing.T) {
			typetests.RunJsonCompareTests(t, tests, convertOnlyLeftToIndexedJsonDocument)
		})
		t.Run("compare non-indexed json document with indexed", func(t *testing.T) {
			typetests.RunJsonCompareTests(t, tests, convertOnlyRightToIndexedJsonDocument)
		})
	})

	noError := func(j types.MutableJSON, changed bool, err error) types.MutableJSON {
		require.NoError(t, err)
		require.True(t, changed)
		return j
	}

	largeArray := createLargeDocumentForTesting(t, ctx, ns)
	largeObjectWrapper, err := largeArray.Lookup(ctx, "$[7]")
	largeObject := newIndexedJsonDocumentFromValue(t, ctx, ns, largeObjectWrapper)
	require.NoError(t, err)
	largeDocTests := []typetests.JsonCompareTest{
		{
			Name:  "identical large objects are equal",
			Left:  largeObject,
			Right: largeObject,
			Cmp:   0,
		},
		{
			Name:  "large object < boolean",
			Left:  largeObject,
			Right: true,
			Cmp:   -1,
		},
		{
			Name:  "large object > string",
			Left:  largeObject,
			Right: `"test"`,
			Cmp:   1,
		},
		{
			Name:  "large object > number",
			Left:  largeObject,
			Right: 1,
			Cmp:   1,
		},
		{
			Name:  "large object > null",
			Left:  largeObject,
			Right: `null`,
			Cmp:   1,
		},
		{
			Name:  "inserting an earlier key",
			Left:  largeObject,
			Right: noError(largeObject.Insert(ctx, "$.a", types.MustJSON("1"))),
			Cmp:   -1,
		},
		{
			Name:  "inserting a later key",
			Left:  largeObject,
			Right: noError(largeObject.Insert(ctx, "$.z", types.MustJSON("1"))),
			Cmp:   -1,
		},
		{
			Name:  "large array < boolean",
			Left:  largeArray,
			Right: true,
			Cmp:   -1,
		},
		{
			Name:  "large array > string",
			Left:  largeArray,
			Right: `"test"`,
			Cmp:   1,
		},
		{
			Name:  "large array > number",
			Left:  largeArray,
			Right: 1,
			Cmp:   1,
		},
		{
			Name:  "large array > null",
			Left:  largeArray,
			Right: `null`,
			Cmp:   1,
		},
		{
			Name:  "inserting into end of array makes it greater",
			Left:  largeArray,
			Right: noError(largeArray.ArrayAppend(ctx, "$", types.MustJSON("1"))),
			Cmp:   -1,
		},
		{
			Name:  "inserting high value into beginning of array makes it greater",
			Left:  largeArray,
			Right: noError(largeArray.ArrayInsert(ctx, "$[0]", types.MustJSON("true"))),
			Cmp:   -1,
		},
		{
			Name:  "inserting low value into beginning of array makes it less",
			Left:  largeArray,
			Right: noError(largeArray.ArrayInsert(ctx, "$[0]", types.MustJSON("1"))),
			Cmp:   1,
		},
		{
			Name:  "large array > large object",
			Left:  largeArray,
			Right: largeObject,
			Cmp:   1,
		},
	}
	t.Run("large documents", func(t *testing.T) {
		t.Run("compare two indexed json documents", func(t *testing.T) {
			typetests.RunJsonCompareTests(t, largeDocTests, convertToIndexedJsonDocument)
		})
		t.Run("compare indexed json document with non-indexed", func(t *testing.T) {
			typetests.RunJsonCompareTests(t, largeDocTests, convertOnlyLeftToIndexedJsonDocument)
		})
		t.Run("compare non-indexed json document with indexed", func(t *testing.T) {
			typetests.RunJsonCompareTests(t, largeDocTests, convertOnlyRightToIndexedJsonDocument)
		})
	})
}

// TestIndexedJsonDocument_CompareMatchesInMemory verifies that comparing two IndexedJsonDocuments produces the same
// result as comparing the equivalent in-memory JSONDocuments via types.CompareJSON, across a variety of document
// sizes — including documents large enough to be split across multiple prolly tree chunks. This is the crucial
// invariant: regardless of how a document is stored, comparisons against another document must produce identical
// results.
func TestIndexedJsonDocument_CompareMatchesInMemory(t *testing.T) {
	ctx := sql.NewEmptyContext()
	ns := NewTestNodeStore()

	// parseToInterface converts a raw test input (typically a JSON source string like `{"a": 1}` or `"foo"`)
	// into the corresponding Go value (map / slice / scalar) that JSONDocument.Val expects.
	parseToInterface := func(t *testing.T, raw interface{}) interface{} {
		converted, _, err := types.JSON.Convert(ctx, raw)
		require.NoError(t, err)
		val, err := converted.(sql.JSONWrapper).ToInterface(ctx)
		require.NoError(t, err)
		return val
	}

	// padToForceChunking wraps a parsed JSON value at $.value inside an object also containing thousands of
	// padding entries, so the resulting IndexedJsonDocument spans multiple prolly tree chunks. The padding keys
	// all sort after "value" so the value's location in the canonical walk is the same as for the unpadded form.
	padToForceChunking := func(val interface{}) map[string]interface{} {
		filler := make(map[string]interface{}, 4096)
		for i := 0; i < 4096; i++ {
			filler[fmt.Sprintf("zzzz_%05d", i)] = "lorem ipsum dolor sit amet, consectetur adipiscing elit"
		}
		return map[string]interface{}{
			"value":   val,
			"padding": filler,
		}
	}

	// docPair holds two equivalent representations of a JSON value: one parsed in-memory, one stored as an
	// IndexedJsonDocument.
	type docPair struct {
		inMem   types.JSONDocument
		indexed IndexedJsonDocument
	}

	makePair := func(t *testing.T, val interface{}) docPair {
		inMem := types.JSONDocument{Val: val}
		root, err := SerializeJsonToAddr(ctx, ns, inMem)
		require.NoError(t, err)
		return docPair{
			inMem:   inMem,
			indexed: NewIndexedJsonDocument(root, ns),
		}
	}

	// goldenCmp computes the expected comparison result by going through the canonical in-memory CompareJSON
	// implementation, with both inputs as plain JSONDocuments (no ComparableJSON dispatch).
	goldenCmp := func(t *testing.T, a, b docPair) int {
		cmp, err := types.CompareJSON(ctx, a.inMem.Val, b.inMem.Val)
		require.NoError(t, err)
		return cmp
	}

	// assertAllFormsAgree runs four comparisons for a given (a, b) pair and checks that all yield the same
	// result as the golden in-memory comparison.
	assertAllFormsAgree := func(t *testing.T, name string, a, b docPair) {
		t.Run(name, func(t *testing.T) {
			expected := goldenCmp(t, a, b)

			// indexed <-> indexed
			cmp, err := a.indexed.Compare(ctx, b.indexed)
			require.NoError(t, err)
			require.Equalf(t, expected, cmp, "indexed.Compare(indexed) mismatch")

			// indexed <-> in-memory
			cmp, err = a.indexed.Compare(ctx, b.inMem)
			require.NoError(t, err)
			require.Equalf(t, expected, cmp, "indexed.Compare(in-memory) mismatch")

			// in-memory <-> indexed (via CompareJSON which dispatches to b.indexed.Compare and negates)
			cmp, err = types.CompareJSON(ctx, a.inMem.Val, b.indexed)
			require.NoError(t, err)
			require.Equalf(t, expected, cmp, "CompareJSON(in-memory, indexed) mismatch")
		})
	}

	// Reuse the canonical GMS test cases. Every (left, right, expected) tuple should hold regardless of storage.
	// We skip cases where either side is Go nil (SQL NULL) or where the parsed value is nil (JSON null):
	// types.CompareJSON's CompareNulls dispatch can't tell the two apart, which would make in-memory and
	// indexed forms diverge for those inputs. That ambiguity is a separate, pre-existing issue.
	tests := typetests.JsonCompareTests
	t.Run("small_documents_match_golden", func(t *testing.T) {
		for _, tc := range tests {
			if tc.Left == nil || tc.Right == nil {
				continue
			}
			if parseToInterface(t, tc.Left) == nil || parseToInterface(t, tc.Right) == nil {
				continue
			}
			a := makePair(t, parseToInterface(t, tc.Left))
			b := makePair(t, parseToInterface(t, tc.Right))
			assertAllFormsAgree(t, fmt.Sprintf("%v_vs_%v", tc.Left, tc.Right), a, b)
		}
	})

	// The padded variants take a JSON value and wrap it inside a large object so the underlying storage spans
	// multiple chunks. The pair (left-padded, right-padded) should compare the same way as the underlying values
	// do — the padding is identical on both sides so it cancels out and only the value at $.value differs.
	t.Run("chunked_documents_match_golden", func(t *testing.T) {
		// Sanity check: the padded variant actually chunks.
		probe := makePair(t, padToForceChunking(float64(1)))
		require.Greater(t, probe.indexed.m.Root.Count(), 1,
			"expected padded probe document to be split across multiple chunks; if this fails, the padding "+
				"size needs to grow so we actually exercise the chunked path")

		for _, tc := range tests {
			if tc.Left == nil || tc.Right == nil {
				continue
			}
			if parseToInterface(t, tc.Left) == nil || parseToInterface(t, tc.Right) == nil {
				continue
			}
			a := makePair(t, padToForceChunking(parseToInterface(t, tc.Left)))
			b := makePair(t, padToForceChunking(parseToInterface(t, tc.Right)))
			assertAllFormsAgree(t, fmt.Sprintf("padded_%v_vs_%v", tc.Left, tc.Right), a, b)
		}
	})

	type pair struct {
		name string
		a, b interface{}
	}
	caseAnalysisPairs := []pair{
		{"disjoint_single_keys", `{"a": 1}`, `{"b": 1}`},
		{"shared_prefix_then_disjoint", `{"a": 1, "c": 2}`, `{"a": 1, "b": 3}`},
		{"unique_key_in_first_position", `{"x": 1, "c": 2}`, `{"x": 2, "b": 1}`},
		{"strict_prefix_short_first", `{"a": 1}`, `{"a": 1, "b": 2}`},
		{"strict_prefix_long_first", `{"a": 1, "b": 2}`, `{"a": 1}`},
		{"empty_vs_nonempty", `{}`, `{"a": 1}`},
		{"inside_object", `{"outer": {"a": 1}}`, `{"outer": {"b": 1}}`},
		{"inside_object", `{"outer": {"a": 1}}`, `{"outer": {"a": 1, "b": 2}}`},
		{"inside_array", `[{"a": 1}]`, `[{"b": 1}]`},
		{"inside_array", `[{"a": 1}]`, `[{"a": 1, "b": 2}]`},
		{"array_with_modified_element", `[1, 2, 3]`, `[1, 5, 3]`},

		// Same outer keys, different nested values.
		{"deeply_nested_modified", `{"a": {"b": {"c": 1}}}`, `{"a": {"b": {"c": 2}}}`},
	}
	t.Run("case_analysis_unchunked", func(t *testing.T) {
		for _, p := range caseAnalysisPairs {
			a := makePair(t, parseToInterface(t, p.a))
			b := makePair(t, parseToInterface(t, p.b))
			assertAllFormsAgree(t, p.name, a, b)
		}
	})
	t.Run("case_analysis_chunked", func(t *testing.T) {
		for _, p := range caseAnalysisPairs {
			a := makePair(t, padToForceChunking(parseToInterface(t, p.a)))
			b := makePair(t, padToForceChunking(parseToInterface(t, p.b)))
			assertAllFormsAgree(t, "padded_"+p.name, a, b)
		}
	})
}

// Test that we can write a JSON document with a multi-MB string value into storage and read it back.
func TestIndexedJsonDocument_CreateLargeStringValues(t *testing.T) {
	ctx := sql.NewEmptyContext()
	ns := NewTestNodeStore()
	docMap := make(map[string]interface{})
	value := strings.Repeat("x", 2097152)
	docMap["key"] = value
	doc, _, err := types.JSON.Convert(ctx, docMap)
	require.NoError(t, err)
	root, err := SerializeJsonToAddr(ctx, ns, doc.(sql.JSONWrapper))
	require.NoError(t, err)
	indexedDoc, err := NewJSONDoc(root.HashOf(), ns).ToIndexedJSONDocument(ctx)
	lookup, err := types.LookupJSONValue(ctx, indexedDoc, "$.key")
	require.NoError(t, err)
	extractedValue, _, err := types.LongText.Convert(ctx, lookup)
	require.NoError(t, err)
	require.Equal(t, "\""+value+"\"", extractedValue)
}

func TestIndexedJsonDocument_EscapedPaths(t *testing.T) {
	ctx := sql.NewEmptyContext()
	ns := NewTestNodeStore()

	mustConvertJSON := func(t *testing.T, v interface{}) sql.JSONWrapper {
		doc, _, err := types.JSON.Convert(ctx, v)
		require.NoError(t, err)
		return doc.(sql.JSONWrapper)
	}

	assertDocEquals := func(t *testing.T, expectedJSON string, actual sql.JSONWrapper) {
		expected := mustConvertJSON(t, expectedJSON)
		// Ensure the document's raw JSON bytes are valid and unmarshal cleanly.
		_, err := actual.ToInterface(ctx)
		require.NoError(t, err)
		cmp, err := types.JSON.Compare(ctx, expected, actual)
		require.NoError(t, err)
		require.Equalf(t, 0, cmp, "expected %v, got %v", expected, actual)
	}

	t.Run("insert unicode newline escape then lookup via alternate escapes", func(t *testing.T) {
		doc := newIndexedJsonDocumentFromValue(t, ctx, ns, `{}`)
		updated, changed, err := doc.Insert(ctx, `$."b\u000A"`, mustConvertJSON(t, 1))
		require.NoError(t, err)
		require.True(t, changed)
		assertDocEquals(t, `{"b\n": 1}`, updated)

		for _, path := range []string{`$."b\n"`, `$."b\u000A"`, `$."b\u000a"`} {
			got, err := types.LookupJSONValue(ctx, updated, path)
			require.NoError(t, err, "path %s", path)
			require.NotNil(t, got, "path %s", path)
			assertDocEquals(t, `1`, got)
		}
	})

	t.Run("multiple escape representations match existing keys without duplicates", func(t *testing.T) {
		cases := []struct {
			name         string
			initialJSON  string
			paths        []string
			replacedJSON string
		}{
			{
				name:         "newline escapes",
				initialJSON:  `{"b\n": 1}`,
				paths:        []string{`$."b\n"`, `$."b\u000A"`, `$."b\u000a"`},
				replacedJSON: `{"b\n": 2}`,
			},
			{
				name:         "tab escapes",
				initialJSON:  `{"b\t": 1}`,
				paths:        []string{`$."b\t"`, `$."b\u0009"`},
				replacedJSON: `{"b\t": 2}`,
			},
			{
				name:         "carriage return escapes",
				initialJSON:  `{"b\r": 1}`,
				paths:        []string{`$."b\r"`, `$."b\u000D"`, `$."b\u000d"`},
				replacedJSON: `{"b\r": 2}`,
			},
			{
				name:         "control hex case insensitivity",
				initialJSON:  `{"a\u000bb": 1}`,
				paths:        []string{`$."a\u000bb"`, `$."a\u000Bb"`},
				replacedJSON: `{"a\u000bb": 2}`,
			},
			{
				name:         "escaped forward slash",
				initialJSON:  `{"a/b": 1}`,
				paths:        []string{`$."a/b"`, `$."a\/b"`, `$."a\u002fb"`, `$."a\u002Fb"`},
				replacedJSON: `{"a/b": 2}`,
			},
			{
				name:         "printable unicode escape",
				initialJSON:  `{"a": 1}`,
				paths:        []string{`$.a`, `$."a"`, `$."\u0061"`},
				replacedJSON: `{"a": 2}`,
			},
			{
				name:         "quote escapes",
				initialJSON:  `{"\"": 1}`,
				paths:        []string{`$."\""`, `$."\u0022"`},
				replacedJSON: `{"\"": 2}`,
			},
			{
				name:         "backslash escapes",
				initialJSON:  `{"\\": 1}`,
				paths:        []string{`$."\\"`, `$."\u005C"`, `$."\u005c"`},
				replacedJSON: `{"\\": 2}`,
			},
			{
				name:         "surrogate pair",
				initialJSON:  `{"😀": 1}`,
				paths:        []string{`$."😀"`, `$."\uD83D\uDE00"`, `$."\ud83d\ude00"`},
				replacedJSON: `{"😀": 2}`,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				doc := newIndexedJsonDocumentFromValue(t, ctx, ns, tc.initialJSON)
				for _, path := range tc.paths {
					// Lookup must find the existing key.
					got, err := doc.Lookup(ctx, path)
					require.NoError(t, err, "lookup %s", path)
					require.NotNil(t, got, "lookup %s returned nil", path)
					assertDocEquals(t, `1`, got)

					// Insert on existing key must be a no-op (must not create duplicate keys).
					inserted, changed, err := doc.Insert(ctx, path, mustConvertJSON(t, 2))
					require.NoError(t, err, "insert %s", path)
					require.False(t, changed, "insert %s should be no-op", path)
					assertDocEquals(t, tc.initialJSON, inserted)

					// Replace must update the existing key.
					replaced, changed, err := doc.Replace(ctx, path, mustConvertJSON(t, 2))
					require.NoError(t, err, "replace %s", path)
					require.True(t, changed, "replace %s should modify", path)
					assertDocEquals(t, tc.replacedJSON, replaced)

					// Set must update the existing key without duplicating.
					setDoc, changed, err := doc.Set(ctx, path, mustConvertJSON(t, 2))
					require.NoError(t, err, "set %s", path)
					require.True(t, changed, "set %s should modify", path)
					assertDocEquals(t, tc.replacedJSON, setDoc)
					if indexed, ok := setDoc.(IndexedJsonDocument); ok {
						rawBytes, err := indexed.GetBytes(ctx)
						require.NoError(t, err)
						require.Equal(t, 1, strings.Count(string(rawBytes), ":"), "duplicate key in bytes: %s", string(rawBytes))
					}

					// Remove must delete the key.
					removed, changed, err := doc.Remove(ctx, path)
					require.NoError(t, err, "remove %s", path)
					require.True(t, changed, "remove %s should modify", path)
					assertDocEquals(t, `{}`, removed)
				}
			})
		}
	})

	t.Run("insert keys with quotes and backslashes produces valid JSON", func(t *testing.T) {
		cases := []struct {
			name     string
			path     string
			expected string
		}{
			{"escaped quote", `$."a\"b"`, `{"a\"b": 1}`},
			{"unicode quote", `$."a\u0022b"`, `{"a\"b": 1}`},
			{"escaped backslash", `$."a\\b"`, `{"a\\b": 1}`},
			{"unicode backslash", `$."a\u005Cb"`, `{"a\\b": 1}`},
			{"escaped backslash and quote", `$."a\\\"b"`, `{"a\\\"b": 1}`},
			{"trailing backslash", `$."a\\"`, `{"a\\": 1}`},
			{"all short escapes", `$."a\b\f\n\r\t\/\\\""`, `{"a\b\f\n\r\t/\\\"": 1}`},
			{"surrogate pair", `$."\uD83D\uDE00"`, `{"😀": 1}`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				doc := newIndexedJsonDocumentFromValue(t, ctx, ns, `{}`)
				updated, changed, err := doc.Insert(ctx, tc.path, mustConvertJSON(t, 1))
				require.NoError(t, err)
				require.True(t, changed)
				assertDocEquals(t, tc.expected, updated)

				got, err := types.LookupJSONValue(ctx, updated, tc.path)
				require.NoError(t, err)
				require.NotNil(t, got)
				assertDocEquals(t, `1`, got)
			})
		}
	})

	t.Run("invalid escape sequences return error", func(t *testing.T) {
		doc := newIndexedJsonDocumentFromValue(t, ctx, ns, `{"a": 1}`)
		invalidPaths := []string{
			`$."a\q"`,
			`$."a\u12"`,
			`$."a\uZZZZ"`,
			`$."a\uD800"`,
			"$." + "\"a\nb\"",
		}
		for _, path := range invalidPaths {
			_, err := doc.Lookup(ctx, path)
			require.Error(t, err, "lookup %q should fail", path)
			_, _, err = doc.Insert(ctx, path, mustConvertJSON(t, 1))
			require.Error(t, err, "insert %q should fail", path)
		}
	})

	t.Run("in-memory diff keys match indexed diff keys for escaped object keys", func(t *testing.T) {
		fromDoc := types.MustJSON(`{"a\\b": 1, "b\n": 1}`)
		toDoc := types.MustJSON(`{"a\\b": 2, "b\n": 2}`)

		inMemDiffer, err := NewJsonDiffer(ctx, fromDoc, toDoc)
		require.NoError(t, err)
		indexedFrom := newIndexedJsonDocumentFromValue(t, ctx, ns, fromDoc)
		indexedTo := newIndexedJsonDocumentFromValue(t, ctx, ns, toDoc)
		indexedDiffer, err := NewIndexedJsonDiffer(ctx, indexedFrom, indexedTo)
		require.NoError(t, err)

		for {
			inMemDiff, inMemErr := inMemDiffer.Next(ctx)
			indexedDiff, indexedErr := indexedDiffer.Next(ctx)
			require.Equal(t, indexedErr, inMemErr)
			if indexedErr != nil {
				break
			}
			require.Equal(t, indexedDiff.Key, inMemDiff.Key)
			// Applying in-memory diff key via SetWithKey must succeed and produce valid JSON.
			merged, changed, err := indexedFrom.SetWithKey(ctx, inMemDiff.Key, inMemDiff.To)
			require.NoError(t, err)
			require.True(t, changed)
			_, err = merged.ToInterface(ctx)
			require.NoError(t, err)
		}
	})
}

func TestIndexedJsonDocument_EscapedKeySortOrder(t *testing.T) {
	ctx := sql.NewEmptyContext()
	ns := NewTestNodeStore()

	mustConvertJSON := func(t *testing.T, v interface{}) sql.JSONWrapper {
		doc, _, err := types.JSON.Convert(ctx, v)
		require.NoError(t, err)
		return doc.(sql.JSONWrapper)
	}

	t.Run("control char key before ASCII uppercase key", func(t *testing.T) {
		// Unescaped order: "\n" (0x0A) < "A" (0x41).
		// Escaped order: `\n` starts with `\` (0x5C) > "A" (0x41).
		doc := newIndexedJsonDocumentFromValue(t, ctx, ns, `{"\n": 1, "A": 2}`)

		gotA, err := doc.Lookup(ctx, `$.A`)
		require.NoError(t, err)
		require.NotNil(t, gotA, "Lookup($.A) should find key A after control-char key")
		cmp, err := types.JSON.Compare(ctx, mustConvertJSON(t, 2), gotA)
		require.NoError(t, err)
		require.Equal(t, 0, cmp)

		gotNL, err := doc.Lookup(ctx, `$."\n"`)
		require.NoError(t, err)
		require.NotNil(t, gotNL)
		cmp, err = types.JSON.Compare(ctx, mustConvertJSON(t, 1), gotNL)
		require.NoError(t, err)
		require.Equal(t, 0, cmp)

		// Inserting existing key A must be a no-op, not insert a duplicate.
		_, changed, err := doc.Insert(ctx, `$.A`, mustConvertJSON(t, 3))
		require.NoError(t, err)
		require.False(t, changed, "Insert($.A) should be no-op")

		// Setting key A must update A to 3.
		updated, changed, err := doc.Set(ctx, `$.A`, mustConvertJSON(t, 3))
		require.NoError(t, err)
		require.True(t, changed)
		cmp, err = types.JSON.Compare(ctx, mustConvertJSON(t, `{"\n": 1, "A": 3}`), updated)
		require.NoError(t, err)
		require.Equal(t, 0, cmp)

		// Removing key A must leave only "\n".
		removed, changed, err := doc.Remove(ctx, `$.A`)
		require.NoError(t, err)
		require.True(t, changed)
		cmp, err = types.JSON.Compare(ctx, mustConvertJSON(t, `{"\n": 1}`), removed)
		require.NoError(t, err)
		require.Equal(t, 0, cmp)

		// Compare two IndexedJsonDocuments with control-char keys must match in-memory CompareJSON.
		doc2 := newIndexedJsonDocumentFromValue(t, ctx, ns, `{"\n": 1, "A": 3}`)
		expectedCmp, err := types.CompareJSON(ctx, types.MustJSON(`{"\n": 1, "A": 2}`).Val, types.MustJSON(`{"\n": 1, "A": 3}`).Val)
		require.NoError(t, err)
		actualCmp, err := doc.Compare(ctx, doc2)
		require.NoError(t, err)
		require.Equal(t, expectedCmp, actualCmp)
	})

	t.Run("U+2028 and U+2029 keys after lowercase ASCII key", func(t *testing.T) {
		// Unescaped order: "a" (0x61) < "\u2028" (0xE2 0x80 0xA8) < "\u2029" (0xE2 0x80 0xA9).
		// Go's encoding/json escapes U+2028 and U+2029 as `\u2028` and `\u2029` (starting with 0x5C < 0x61).
		doc := newIndexedJsonDocumentFromValue(t, ctx, ns, `{"a": 1, "\u2028": 2, "\u2029": 3}`)

		gotA, err := doc.Lookup(ctx, `$.a`)
		require.NoError(t, err)
		require.NotNil(t, gotA)
		cmp, err := types.JSON.Compare(ctx, mustConvertJSON(t, 1), gotA)
		require.NoError(t, err)
		require.Equal(t, 0, cmp)

		got2028, err := doc.Lookup(ctx, `$."\u2028"`)
		require.NoError(t, err)
		require.NotNil(t, got2028)
		cmp, err = types.JSON.Compare(ctx, mustConvertJSON(t, 2), got2028)
		require.NoError(t, err)
		require.Equal(t, 0, cmp)

		got2029, err := doc.Lookup(ctx, `$."\u2029"`)
		require.NoError(t, err)
		require.NotNil(t, got2029)
		cmp, err = types.JSON.Compare(ctx, mustConvertJSON(t, 3), got2029)
		require.NoError(t, err)
		require.Equal(t, 0, cmp)
	})

	t.Run("multi-chunk document with control char and U+2028 keys", func(t *testing.T) {
		m := make(map[string]interface{}, 200)
		// Keys across the full byte range: control chars (< 0x20), ASCII < '\' (0x20-0x5B),
		// ASCII > '\' (0x5D-0x7E), and U+2028/U+2029 (> 0x7F but escaped with '\').
		valPad := strings.Repeat("padding_value_", 20)
		for i := 0; i < 40; i++ {
			m[fmt.Sprintf("\n_ctrl_%03d", i)] = valPad
			m[fmt.Sprintf("\t_ctrl_%03d", i)] = valPad
			m[fmt.Sprintf("A_upper_%03d", i)] = valPad
			m[fmt.Sprintf("a_lower_%03d", i)] = valPad
			m[fmt.Sprintf("\u2028_sep_%03d", i)] = valPad
		}
		m["\n"] = float64(1)
		m["A"] = float64(2)
		m["a"] = float64(3)
		m["\u2028"] = float64(4)

		doc := newIndexedJsonDocumentFromValue(t, ctx, ns, m)
		require.Greater(t, doc.m.Root.Count(), 1, "expected multi-chunk document")

		checks := []struct {
			path string
			want float64
		}{
			{`$."\n"`, 1},
			{`$.A`, 2},
			{`$.a`, 3},
			{`$."\u2028"`, 4},
		}
		for _, c := range checks {
			got, err := doc.Lookup(ctx, c.path)
			require.NoError(t, err, "lookup %s", c.path)
			require.NotNil(t, got, "lookup %s returned nil", c.path)
			cmp, err := types.JSON.Compare(ctx, mustConvertJSON(t, c.want), got)
			require.NoError(t, err)
			require.Equal(t, 0, cmp, "lookup %s mismatch", c.path)
		}

		// Mutate key "A" in the multi-chunk doc and verify equality with in-memory JSONDocument.
		updated, changed, err := doc.Set(ctx, `$.A`, mustConvertJSON(t, 99))
		require.NoError(t, err)
		require.True(t, changed)
		m["A"] = float64(99)
		cmp, err := types.JSON.Compare(ctx, types.JSONDocument{Val: m}, updated)
		require.NoError(t, err)
		require.Equal(t, 0, cmp)
	})
}

func TestIndexedJsonDocument_GoVersionEscapeCompatibility(t *testing.T) {
	ctx := sql.NewEmptyContext()
	ns := NewTestNodeStore()

	mustConvertJSON := func(t *testing.T, v interface{}) sql.JSONWrapper {
		doc, _, err := types.JSON.Convert(ctx, v)
		require.NoError(t, err)
		return doc.(sql.JSONWrapper)
	}

	newIndexedFromRawJSON := func(t *testing.T, raw string) IndexedJsonDocument {
		root, err := SerializeJsonToAddr(ctx, ns, types.NewLazyJSONDocument([]byte(raw)))
		require.NoError(t, err)
		return NewIndexedJsonDocument(root, ns)
	}

	t.Run("single-chunk pre-Go1.24 u0008/u000c escapes vs Go1.24+ b/f escapes", func(t *testing.T) {
		oldGoDoc := newIndexedFromRawJSON(t, `{"a\u0008b":1,"c\u000cd":2}`)
		newGoDoc := newIndexedFromRawJSON(t, `{"a\bb":1,"c\fd":2}`)

		for _, docCase := range []struct {
			name string
			doc  IndexedJsonDocument
		}{
			{"old Go u0008/u000c bytes", oldGoDoc},
			{"new Go b/f bytes", newGoDoc},
		} {
			t.Run(docCase.name, func(t *testing.T) {
				for _, path := range []string{`$."a\bb"`, `$."a\u0008b"`} {
					got, err := docCase.doc.Lookup(ctx, path)
					require.NoError(t, err, "lookup %s", path)
					require.NotNil(t, got, "lookup %s returned nil", path)
					cmp, err := types.JSON.Compare(ctx, mustConvertJSON(t, 1), got)
					require.NoError(t, err)
					require.Equal(t, 0, cmp)

					_, changed, err := docCase.doc.Insert(ctx, path, mustConvertJSON(t, 9))
					require.NoError(t, err, "insert %s", path)
					require.False(t, changed, "insert %s should be no-op", path)

					replaced, changed, err := docCase.doc.Replace(ctx, path, mustConvertJSON(t, 9))
					require.NoError(t, err, "replace %s", path)
					require.True(t, changed, "replace %s should modify", path)
					cmp, err = types.JSON.Compare(ctx, mustConvertJSON(t, `{"a\bb":9,"c\fd":2}`), replaced)
					require.NoError(t, err)
					require.Equal(t, 0, cmp)
				}
				for _, path := range []string{`$."c\fd"`, `$."c\u000cd"`, `$."c\u000Cd"`} {
					got, err := docCase.doc.Lookup(ctx, path)
					require.NoError(t, err, "lookup %s", path)
					require.NotNil(t, got, "lookup %s returned nil", path)
					cmp, err := types.JSON.Compare(ctx, mustConvertJSON(t, 2), got)
					require.NoError(t, err)
					require.Equal(t, 0, cmp)
				}
			})
		}

		// Comparing old-Go and new-Go IndexedJsonDocuments with identical logical content must report equal.
		cmp, err := oldGoDoc.Compare(ctx, newGoDoc)
		require.NoError(t, err)
		require.Equal(t, 0, cmp)
	})

	t.Run("multi-chunk pre-Go1.24 u0008/u000c escapes vs Go1.24+ b/f escapes", func(t *testing.T) {
		valPad := strings.Repeat("padding_value_", 25)
		var oldBuf, newBuf strings.Builder
		oldBuf.WriteByte('{')
		newBuf.WriteByte('{')
		for i := 0; i < 60; i++ {
			if i > 0 {
				oldBuf.WriteByte(',')
				newBuf.WriteByte(',')
			}
			fmt.Fprintf(&oldBuf, `"k\u0008_%03d":"%s"`, i, valPad)
			fmt.Fprintf(&newBuf, `"k\b_%03d":"%s"`, i, valPad)
		}
		for i := 0; i < 60; i++ {
			fmt.Fprintf(&oldBuf, `,"k\u000c_%03d":"%s"`, i, valPad)
			fmt.Fprintf(&newBuf, `,"k\f_%03d":"%s"`, i, valPad)
		}
		oldBuf.WriteByte('}')
		newBuf.WriteByte('}')

		oldGoDoc := newIndexedFromRawJSON(t, oldBuf.String())
		newGoDoc := newIndexedFromRawJSON(t, newBuf.String())
		require.Greater(t, oldGoDoc.m.Root.Count(), 1, "expected multi-chunk old-Go doc")
		require.Greater(t, newGoDoc.m.Root.Count(), 1, "expected multi-chunk new-Go doc")

		for _, idx := range []int{0, 29, 59} {
			for _, path := range []string{
				fmt.Sprintf(`$."k\b_%03d"`, idx),
				fmt.Sprintf(`$."k\u0008_%03d"`, idx),
				fmt.Sprintf(`$."k\f_%03d"`, idx),
				fmt.Sprintf(`$."k\u000c_%03d"`, idx),
			} {
				gotOld, err := oldGoDoc.Lookup(ctx, path)
				require.NoError(t, err, "oldGoDoc lookup %s", path)
				require.NotNil(t, gotOld, "oldGoDoc lookup %s returned nil", path)

				gotNew, err := newGoDoc.Lookup(ctx, path)
				require.NoError(t, err, "newGoDoc lookup %s", path)
				require.NotNil(t, gotNew, "newGoDoc lookup %s returned nil", path)
			}
		}

		cmp, err := oldGoDoc.Compare(ctx, newGoDoc)
		require.NoError(t, err)
		require.Equal(t, 0, cmp)
	})

	t.Run("string values with u0008/u000c vs b/f escapes do not mask later differences", func(t *testing.T) {
		oldGoDoc := newIndexedFromRawJSON(t, `{"v":"a\u0008b\u000cc","z":1}`)
		newGoDoc := newIndexedFromRawJSON(t, `{"v":"a\bb\fc","z":2}`)
		cmp, err := oldGoDoc.Compare(ctx, newGoDoc)
		require.NoError(t, err)
		require.Equal(t, -1, cmp)
	})
}
