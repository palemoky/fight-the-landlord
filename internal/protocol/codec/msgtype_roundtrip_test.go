package codec

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/palemoky/fight-the-landlord/internal/protocol"
)

// declaredMessageTypes 从 protocol/message.go 里读出所有 MessageType 常量，
// 这样新增消息类型时不用记得回来改这份测试。
func declaredMessageTypes(t *testing.T) map[string]string {
	t.Helper()

	file, err := parser.ParseFile(token.NewFileSet(), "../message.go", nil, 0)
	require.NoError(t, err)

	types := make(map[string]string)
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			ident, ok := vs.Type.(*ast.Ident)
			if !ok || ident.Name != "MessageType" || len(vs.Values) != 1 {
				continue
			}
			lit, ok := vs.Values[0].(*ast.BasicLit)
			if !ok {
				continue
			}
			value, err := strconv.Unquote(lit.Value)
			require.NoError(t, err)
			types[vs.Names[0].Name] = value
		}
	}
	return types
}

// 每个消息类型都必须能经编码、解码后还原。
// 类型字符串若和 proto 枚举对不上，编码时会落成未知类型，对端收到的就是一条无法识别的消息。
func TestEveryMessageTypeSurvivesEncoding(t *testing.T) {
	t.Parallel()

	types := declaredMessageTypes(t)
	require.Greater(t, len(types), 40, "应当读到全部消息类型常量")

	for name, value := range types {
		data, err := Encode(&protocol.Message{Type: protocol.MessageType(value)})
		require.NoError(t, err, name)

		decoded, err := Decode(data)
		require.NoError(t, err, name)
		assert.Equal(t, value, string(decoded.Type), "%s (%q) 编码后类型丢失", name, value)
	}
}
