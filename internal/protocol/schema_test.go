package protocol

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"bsetup-push/internal/protocol/pb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// protoDir — схема, скопированная из оригинала дословно. Она и есть эталон:
// сгенерированный код сверяется с ней, а не наоборот (FR-24).
const protoDir = "../../api/proto"

// protoFiles — файлы схемы и соответствующие им дескрипторы сгенерированного
// пакета. Пара «файл ↔ дескриптор» задана явно: молчаливое расхождение состава
// (файл добавили, генерацию не прогнали) обязано падать здесь.
var protoFiles = map[string]protoreflect.FileDescriptor{
	"receiver.proto": pb.File_receiver_proto,
	"request.proto":  pb.File_request_proto,
	"response.proto": pb.File_response_proto,
	"sender.proto":   pb.File_sender_proto,
}

// protoScalarKinds — соответствие скалярных типов схемы и видов поля в
// дескрипторе. Различие fixed32 и uint32 здесь принципиально: на проводе это
// разные wire type, и подмена не видна в тесте Go ↔ Go.
var protoScalarKinds = map[string]protoreflect.Kind{
	"bool":    protoreflect.BoolKind,
	"bytes":   protoreflect.BytesKind,
	"fixed32": protoreflect.Fixed32Kind,
	"string":  protoreflect.StringKind,
	"uint32":  protoreflect.Uint32Kind,
}

type protoField struct {
	Type     string
	Name     string
	Number   int32
	Repeated bool
}

type protoMessage struct {
	Name   string
	Fields []protoField
}

var (
	reMessage   = regexp.MustCompile(`^message (\w+)$`)
	reEnum      = regexp.MustCompile(`^enum (\w+)$`)
	reOneof     = regexp.MustCompile(`^oneof (\w+)$`)
	reField     = regexp.MustCompile(`^(repeated )?([A-Za-z_][\w.]*) ([A-Za-z_]\w*) = (\d+);$`)
	reEnumValue = regexp.MustCompile(`^([A-Za-z_]\w*) = (\d+);$`)
)

// Сгенерированный код обязан соответствовать схеме построчно: каждое
// сообщение, каждое поле, каждый номер и каждый тип. Тест ловит и правку .proto
// без перегенерации, и правку сгенерированного файла руками (FR-24).
func TestGeneratedDescriptorsMatchProtoSchemaFieldByField(t *testing.T) {
	for file, fd := range protoFiles {
		t.Run(file, func(t *testing.T) {
			messages, enums := parseProtoFile(t, filepath.Join(protoDir, file))

			assert.Equalf(t, len(messages), fd.Messages().Len(),
				"число сообщений в %s и в дескрипторе обязано совпадать", file)
			assert.Equalf(t, len(enums), fd.Enums().Len(),
				"число перечислений в %s и в дескрипторе обязано совпадать", file)

			for _, m := range messages {
				md := fd.Messages().ByName(protoreflect.Name(m.Name))
				require.NotNilf(t, md, "сообщение %s объявлено в %s, но отсутствует в сгенерированном коде", m.Name, file)
				assertMessageMatches(t, file, m, md)
			}

			for name, values := range enums {
				ed := fd.Enums().ByName(protoreflect.Name(name))
				require.NotNilf(t, ed, "перечисление %s объявлено в %s, но отсутствует в сгенерированном коде", name, file)
				assert.Equalf(t, len(values), ed.Values().Len(), "число значений %s обязано совпадать", name)
				for valueName, number := range values {
					vd := ed.Values().ByName(protoreflect.Name(valueName))
					require.NotNilf(t, vd, "значение %s.%s отсутствует в сгенерированном коде", name, valueName)
					assert.EqualValuesf(t, number, vd.Number(), "номер значения %s.%s обязан совпадать", name, valueName)
				}
			}
		})
	}
}

func assertMessageMatches(t *testing.T, file string, m protoMessage, md protoreflect.MessageDescriptor) {
	t.Helper()

	require.Equalf(t, len(m.Fields), md.Fields().Len(),
		"число полей %s в %s и в дескрипторе обязано совпадать", m.Name, file)

	for _, f := range m.Fields {
		fd := md.Fields().ByName(protoreflect.Name(f.Name))
		require.NotNilf(t, fd, "поле %s.%s объявлено в %s, но отсутствует в сгенерированном коде", m.Name, f.Name, file)

		assert.EqualValuesf(t, f.Number, fd.Number(),
			"номер поля %s.%s обязан совпадать со схемой: номер — часть провода", m.Name, f.Name)
		assert.Equalf(t, f.Repeated, fd.Cardinality() == protoreflect.Repeated,
			"повторяемость поля %s.%s обязана совпадать со схемой", m.Name, f.Name)

		if kind, scalar := protoScalarKinds[f.Type]; scalar {
			assert.Equalf(t, kind, fd.Kind(),
				"тип поля %s.%s в схеме — %s; подмена типа меняет wire type и ломает клиентов", m.Name, f.Name, f.Type)
			continue
		}

		switch fd.Kind() {
		case protoreflect.MessageKind:
			assert.Equalf(t, f.Type, string(fd.Message().Name()),
				"поле %s.%s обязано ссылаться на сообщение %s", m.Name, f.Name, f.Type)
		case protoreflect.EnumKind:
			assert.Equalf(t, f.Type, string(fd.Enum().Name()),
				"поле %s.%s обязано ссылаться на перечисление %s", m.Name, f.Name, f.Type)
		default:
			t.Errorf("поле %s.%s имеет тип %s, не разобранный ни как скаляр, ни как ссылка", m.Name, f.Name, f.Type)
		}
	}
}

// Отдельная проверка того самого места, где «очевидная» правка тихо ломает
// совместимость: created — fixed32 с номером 4, а не uint32
// (docs/compatibility.md §7.1, api/proto/README.md).
func TestOutgoingMessageCreatedIsFixed32(t *testing.T) {
	md := (&pb.OutgoingMessage{}).ProtoReflect().Descriptor()

	fd := md.Fields().ByName("created")
	require.NotNilf(t, fd, "поле created обязано существовать в OutgoingMessage")

	assert.Equalf(t, protoreflect.Fixed32Kind, fd.Kind(),
		"created обязано быть fixed32: uint32 дал бы varint и сломал бы PHP- и JS-клиентов")
	assert.EqualValuesf(t, 4, fd.Number(), "номер поля created — 4")

	expiry := md.Fields().ByName("expiry")
	require.NotNil(t, expiry)
	assert.Equalf(t, protoreflect.Uint32Kind, expiry.Kind(),
		"соседнее поле expiry — обычный uint32: fixed32 у created выбран избирательно, а не по недосмотру")
}

// Схема — внешний контракт, а не наш файл: она не приводится к стилю. Тест
// закрепляет то, что отличает её от «причёсанной» версии, — сохранённый
// php_namespace оригинала и отсутствие package (api/proto/README.md, buf.yaml).
func TestProtoSchemaKeepsOriginalShape(t *testing.T) {
	for file := range protoFiles {
		t.Run(file, func(t *testing.T) {
			src := readProtoFile(t, filepath.Join(protoDir, file))

			assert.Containsf(t, src, `syntax = "proto3";`, "схема оригинала — proto3")
			assert.Containsf(t, src, `option php_namespace = "Bitrix\\Pull\\Protobuf";`,
				"php_namespace сохранён намеренно: расхождение с оригиналом обязано проверяться обычным diff")
			assert.Containsf(t, src, `option go_package = "bsetup-push/internal/protocol/pb";`,
				"go_package — единственная правка относительно оригинала")

			for _, line := range strings.Split(src, "\n") {
				assert.Falsef(t, strings.HasPrefix(strings.TrimSpace(line), "package "),
					"объявления package в оригинале нет, и добавлять его нельзя: %s", line)
			}
		})
	}
}

func readProtoFile(t *testing.T, path string) string {
	t.Helper()
	src, err := os.ReadFile(path)
	require.NoErrorf(t, err, "файл схемы %s обязан существовать", path)
	return string(src)
}

// parseProtoFile читает схему как текст, а не через дескрипторы: смысл теста в
// том, чтобы сравнить два независимых представления одного контракта.
func parseProtoFile(t *testing.T, path string) ([]protoMessage, map[string]map[string]int32) {
	t.Helper()

	var (
		messages []protoMessage
		enums    = map[string]map[string]int32{}
		current  *protoMessage
		enumName string
		depth    int
	)

	for _, raw := range strings.Split(readProtoFile(t, path), "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case line == "" || strings.HasPrefix(line, "//"):
		case line == "{":
			depth++
		case line == "}":
			depth--
			if depth == 0 {
				if current != nil {
					messages = append(messages, *current)
					current = nil
				}
				enumName = ""
			}
		case reMessage.MatchString(line):
			current = &protoMessage{Name: reMessage.FindStringSubmatch(line)[1]}
		case reEnum.MatchString(line):
			enumName = reEnum.FindStringSubmatch(line)[1]
			enums[enumName] = map[string]int32{}
		case reOneof.MatchString(line):
		case reField.MatchString(line) && current != nil:
			m := reField.FindStringSubmatch(line)
			number, err := strconv.ParseInt(m[4], 10, 32)
			require.NoErrorf(t, err, "номер поля в строке %q обязан быть числом", line)
			current.Fields = append(current.Fields, protoField{
				Repeated: m[1] != "",
				Type:     m[2],
				Name:     m[3],
				Number:   int32(number),
			})
		case reEnumValue.MatchString(line) && enumName != "":
			m := reEnumValue.FindStringSubmatch(line)
			number, err := strconv.ParseInt(m[2], 10, 32)
			require.NoErrorf(t, err, "номер значения в строке %q обязан быть числом", line)
			enums[enumName][m[1]] = int32(number)
		case strings.HasPrefix(line, "syntax "), strings.HasPrefix(line, "import "), strings.HasPrefix(line, "option "):
		default:
			t.Fatalf("%s: строка %q не разобрана — схема изменилась, а сверка её больше не покрывает", path, line)
		}
	}

	require.Zerof(t, depth, "%s: несбалансированные скобки", path)
	return messages, enums
}
