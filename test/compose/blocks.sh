#!/usr/bin/env bash
# doc_block <абсолютный путь> <язык> <точная первая строка>
doc_block() {
  DOC_BLOCK_LANGUAGE="$2" DOC_BLOCK_MARKER="$3" awk '
    {
      # Ограждения других языков тоже учитываются: внутри них могут быть примеры Markdown.
      match($0, /^ */)
      line = (RLENGTH <= 3 ? substr($0, RLENGTH + 1) : "")
      n = (match(line, /^(```+|~~~+)/) ? RLENGTH : 0)
      tail = substr(line, n + 1)
      if (width) {
        if (n >= width && substr(line, 1, 1) == fence && tail ~ /^[ \t]*$/) {
          if (hit && ++found == 1) body = buf
          width = hit = 0
        } else {
          if (NR == start + 1) hit = target && $0 == ENVIRON["DOC_BLOCK_MARKER"]
          if (hit) buf = buf $0 "\n"
        }
      } else if (n && (substr(line, 1, 1) == "~" || tail !~ /`/)) {
        fence = substr(line, 1, 1)
        width = n
        start = NR
        sub(/^[ \t]+/, "", tail)
        sub(/[ \t].*$/, "", tail)
        target = (tail == ENVIRON["DOC_BLOCK_LANGUAGE"])
        buf = ""
      }
    }
    END {
      if (hit) reason = "незакрытый блок"
      else if (found > 1) reason = "повтор блока"
      else if (found == 0) reason = "нет блока"
      else { printf "%s", body; exit }
      printf "%s: %s «%s»\n", FILENAME, reason, ENVIRON["DOC_BLOCK_MARKER"] > "/dev/stderr"
      exit 1
    }
  ' "$1"
}
