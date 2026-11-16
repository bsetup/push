package app

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"bsetup-push/internal/channel"
	"bsetup-push/internal/protocol"
	"bsetup-push/internal/protocol/pb"
	"bsetup-push/internal/push"
	"bsetup-push/internal/tenant"
)

// Отчёт inspect: текст на русском, как и вся диагностика процесса (NFR-07).
// Состав разделов зависит только от запроса, но не от драйверов — в этом и
// смысл FR-50: ответ на одинаковые входные данные одинаков и на sqlite, и на
// redis, и на СУБД.

// report печатает разделы в фиксированном порядке: сводка канала, история,
// присутствие, процессы. Порядок фиксирован, потому что вывод сравнивают между
// узлами глазами.
func (o InspectOptions) report(ctx context.Context, d inspectDrivers, t inspectTarget) error {
	if len(t.refs) == 0 {
		if o.Processes {
			return o.printProcesses(ctx, d.presence)
		}
		return nil
	}

	fmt.Fprintf(o.Out, "арендатор: %s\n", t.tenant)
	if err := o.printChannels(ctx, d, t); err != nil {
		return err
	}
	if o.History {
		if err := o.printHistory(ctx, d.store, t); err != nil {
			return err
		}
	}
	if o.Presence {
		if err := o.printPresence(ctx, d.presence, t); err != nil {
			return err
		}
	}
	if o.Processes {
		return o.printProcesses(ctx, d.presence)
	}
	return nil
}

// printChannels — сводка: есть ли на канале подписчики и докуда доехала его
// история. Последний mid спрашивается по каждому каналу отдельно: LastID по
// списку отдаёт наибольший на всех, и канал без единого сообщения был бы
// неотличим от соседнего, в котором сообщения есть.
func (o InspectOptions) printChannels(ctx context.Context, d inspectDrivers, t inspectTarget) error {
	online, err := d.presence.Online(ctx, t.tenant, t.refs)
	if err != nil {
		return fmt.Errorf("метки присутствия: %w", err)
	}
	if len(online) != len(t.refs) {
		return fmt.Errorf("присутствие ответило про %d каналов из %d", len(online), len(t.refs))
	}

	for i, ref := range t.refs {
		last, err := d.store.LastID(ctx, t.tenant, []channel.Ref{ref})
		if err != nil {
			return fmt.Errorf("последний mid канала %d: %w", i+1, err)
		}
		fmt.Fprintf(o.Out, "канал %d: %s\n", i+1, describeRef(ref))
		fmt.Fprintf(o.Out, "  присутствие: %s\n", onlineText(online[i]))
		fmt.Fprintf(o.Out, "  последний mid: %s\n", midText(last))
	}
	return nil
}

// printHistory отдаёт то же, что получил бы подписчик докачкой по курсору, —
// включая пределы 100 на канал и 200 суммарно (FR-30). Пределы названы в
// заголовке: ровно двести записей в выдаче означают, что история ими не
// заканчивается, и продолжать надо с -since по последнему mid.
func (o InspectOptions) printHistory(ctx context.Context, st store, t inspectTarget) error {
	msgs, err := st.Since(ctx, t.tenant, t.refs, t.cursor)
	if err != nil {
		return fmt.Errorf("история канала: %w", err)
	}

	fmt.Fprintf(o.Out, "история: %d (%s, не более 100 на канал и 200 суммарно)\n",
		len(msgs), cursorText(t.cursor))
	for _, m := range msgs {
		id, err := protocol.MessageIDFromBytes(m.GetId())
		if err != nil {
			return fmt.Errorf("mid сообщения: %w", err)
		}
		fmt.Fprintf(o.Out, "  mid: %s\n", id)
		fmt.Fprintf(o.Out, "    создано: %s\n", secondsText(m.GetCreated()))
		fmt.Fprintf(o.Out, "    expiry: %d\n", m.GetExpiry())
		fmt.Fprintf(o.Out, "    отправитель: %s\n", senderText(m.GetSender()))
		// Тело печатается в кавычках Go: перевод строки внутри него иначе
		// разорвал бы запись на две, и вывод перестал бы читаться построчно.
		fmt.Fprintf(o.Out, "    тело: %q\n", m.GetBody())
	}
	return nil
}

// printPresence разбирает метку по частям канала. Части — два ключа одной
// метки (ADR-0009), и расхождение между ними и есть то, ради чего сюда
// смотрят: живой публичный ключ при мёртвом приватном означает, что метку
// поставил не подписчик этого канала.
func (o InspectOptions) printPresence(ctx context.Context, pr presence, t inspectTarget) error {
	type part struct {
		label string
		id    channel.ID
		index int
		ref   channel.Ref
	}

	parts := make([]part, 0, 2*len(t.refs))
	for i, ref := range t.refs {
		parts = append(parts, part{label: "приватная часть", id: ref.Private, index: i + 1,
			ref: channel.Ref{Private: ref.Private}})
		if ref.HasPublic {
			parts = append(parts, part{label: "публичная часть", id: ref.Public, index: i + 1,
				ref: channel.Ref{Public: ref.Public, HasPublic: true}})
		}
	}

	refs := make([]channel.Ref, 0, len(parts))
	for _, p := range parts {
		refs = append(refs, p.ref)
	}
	online, err := pr.Online(ctx, t.tenant, refs)
	if err != nil {
		return fmt.Errorf("метки присутствия по частям канала: %w", err)
	}
	if len(online) != len(parts) {
		return fmt.Errorf("присутствие ответило про %d частей из %d", len(online), len(parts))
	}

	fmt.Fprintln(o.Out, "присутствие:")
	for i, p := range parts {
		fmt.Fprintf(o.Out, "  канал %d %s %s: %s\n", p.index, p.label, p.id.Hex(), onlineText(online[i]))
	}
	return nil
}

// printProcesses — реестр процессов, тот же, по которому ядро решает судьбу
// соединений после разрыва шины (ADR-0044). Порядок задаётся uid, а не
// драйвером: у реестра в памяти он идёт от обхода карты, и вывод двух
// запусков подряд иначе не сравнить.
func (o InspectOptions) printProcesses(ctx context.Context, pr presence) error {
	list, err := pr.Processes(ctx)
	if err != nil {
		return fmt.Errorf("список живых процессов: %w", err)
	}
	slices.SortFunc(list, func(a, b push.ProcessStats) int { return strings.Compare(a.UID, b.UID) })

	fmt.Fprintf(o.Out, "процессы: %d\n", len(list))
	for _, p := range list {
		fmt.Fprintf(o.Out, "  uid: %s\n", p.UID)
		fmt.Fprintf(o.Out, "    pid: %d\n", p.PID)
		fmt.Fprintf(o.Out, "    версия: %s\n", orDash(p.Version))
		fmt.Fprintf(o.Out, "    каналы: %d\n", p.Channels)
		fmt.Fprintf(o.Out, "    websockets: %d\n", p.Websockets)
		fmt.Fprintf(o.Out, "    pollings: %d\n", p.Pollings)
		fmt.Fprintf(o.Out, "    кластер: %s\n", yesNo(p.ClusterMode))
		fmt.Fprintf(o.Out, "    обновлено: %s\n", p.At.UTC().Format(time.RFC3339))
	}
	return nil
}

func printTenants(w io.Writer, list []tenant.Tenant) {
	fmt.Fprintf(w, "арендаторы: %d\n", len(list))
	for _, t := range list {
		fmt.Fprintf(w, "  id: %s\n", t.ID)
		fmt.Fprintf(w, "    имя: %s\n", orDash(t.Name))
		fmt.Fprintf(w, "    client_id: %s\n", orDash(t.ClientID))
		fmt.Fprintf(w, "    хосты: %s\n", orDash(strings.Join(t.Hosts, ", ")))
		fmt.Fprintf(w, "    алгоритм: %s\n", t.Algo)
		// Ключ печатается через сам tenant.Secret: его редакция — свойство
		// типа, а не вежливость вызывающего кода (NFR-22).
		fmt.Fprintf(w, "    ключ: %s\n", t.Key)
		// Защита публикации — только способом: секрет не печатается даже
		// скрытым, как и в выводе config (NFR-22, ADR-0075). В облачном
		// режиме способа нет — публикацию проверяет подпись (ADR-0076).
		if t.PublishAuth != "" {
			fmt.Fprintf(w, "    публикация: %s\n", t.PublishAuth)
		}
		fmt.Fprintf(w, "    включён: %s\n", yesNo(t.Enabled))
	}
}

func describeRef(ref channel.Ref) string {
	if ref.HasPublic {
		return fmt.Sprintf("приватный %s, публичный %s", ref.Private.Hex(), ref.Public.Hex())
	}
	return "приватный " + ref.Private.Hex()
}

// midText отличает пустую историю от заполненной: нулевой mid — это «ничего не
// записано», и печатать его двадцатью шестью нулями значило бы предлагать
// эксплуатанту самому догадаться.
func midText(id protocol.MessageID) string {
	if id.IsZero() {
		return "нет"
	}
	return id.String()
}

// cursorText называет начало выдачи словами: нулевой курсор — это «с начала
// истории», и печатать его как значение значило бы предлагать эксплуатанту
// самому догадаться, что двадцать шесть нулей — не идентификатор сообщения.
func cursorText(id protocol.MessageID) string {
	if id.IsZero() {
		return "с начала истории"
	}
	return "после mid " + id.String()
}

func secondsText(sec uint32) string {
	return time.Unix(int64(sec), 0).UTC().Format(time.RFC3339)
}

func senderText(s *pb.Sender) string {
	if s == nil {
		return "—"
	}
	if len(s.GetId()) == 0 {
		return s.GetType().String()
	}
	return s.GetType().String() + " " + hex.EncodeToString(s.GetId())
}

func onlineText(v bool) string {
	if v {
		return "онлайн"
	}
	return "офлайн"
}

// orDash подставляет прочерк вместо пустого значения: пустота после двоеточия
// читается как обрыв вывода, а не как «поле не заполнено».
func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func yesNo(v bool) string {
	if v {
		return "да"
	}
	return "нет"
}
