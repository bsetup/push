package redis

// Раскладка ключей и слотов Redis Cluster — ADR-0082.

func tenantSlot(prefix, tenant string) string { return prefix + ":{" + tenant + "}:" }
