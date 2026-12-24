package sqldb

import (
	"fmt"
	"math"
	"time"

	"bsetup-push/internal/channel"
)

type indexKey struct {
	public  bool
	channel string
}

func (k indexKey) publicFlag() int {
	if k.public {
		return 1
	}
	return 0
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

func ttlSeconds(d time.Duration) uint32 {
	switch sec := int64(d / time.Second); {
	case sec <= 0:
		return 0
	case sec >= math.MaxUint32:
		return math.MaxUint32
	default:
		return uint32(sec)
	}
}
