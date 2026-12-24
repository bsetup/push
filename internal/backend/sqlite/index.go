package sqlite

import (
	"fmt"

	"bsetup-push/internal/channel"
)

type indexKey struct {
	public  bool
	channel string
}

func indexKeys(rcpt []channel.Ref) ([]indexKey, error) {
	keys := make([]indexKey, 0, len(rcpt))
	for i, r := range rcpt {
		if r.Private.IsZero() && !r.HasPublic {
			return nil, fmt.Errorf("получатель №%d не адресует ни одного канала", i+1)
		}
		if !r.Private.IsZero() {
			keys = append(keys, indexKey{channel: r.Private.Hex()})
		}
		if r.HasPublic {
			keys = append(keys, indexKey{public: true, channel: r.Public.Hex()})
		}
	}
	return keys, nil
}
