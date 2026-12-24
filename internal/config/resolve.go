package config

type ResolvedSource struct {
	Label string

	Name string
	// DSN без пароля; пуст, если источник не использует строку подключения.
	DSN string
	// Retention равен нулю, если источник не хранит поток шины.
	Retention Duration
}

// Порядок источников стабилен для сравнения вывода между узлами.
func (c Config) ResolvedSources() []ResolvedSource {
	bus := driverSource("bus", c.Bus.Driver)
	if c.Bus.Name == DriverRedis {
		bus.Retention = c.Bus.Retention
	}
	return []ResolvedSource{
		driverSource("store", c.Store),
		bus,
		driverSource("presence", c.Presence),
		{Label: "арендаторы", Name: c.Tenants.Source, DSN: tenantsDSN(c.Tenants)},
	}
}

func driverSource(port string, d Driver) ResolvedSource {
	s := ResolvedSource{Label: port, Name: d.Name}
	if driversRequiringDSN[port][d.Name] {
		s.DSN = RedactDSN(d.DSN)
	}
	return s
}

func tenantsDSN(t Tenants) string {
	if t.Source == TenantSourceConfig {
		return ""
	}
	return RedactDSN(t.DSN)
}

type ResolvedTenant struct {
	ID string

	Origin string

	KeyFile string
	// PublishAuth пуст в облачном режиме, где публикацию проверяет подпись.
	PublishAuth string

	PublishSecretFile string
	Enabled           bool
}

// ResolvedTenants не открывает БД; её арендаторов показывает inspect -tenants.
func (c Config) ResolvedTenants() []ResolvedTenant {
	if c.Tenants.Source == TenantSourceSQL {
		return nil
	}
	list := make([]ResolvedTenant, 0, len(c.TenantList))
	for _, t := range c.TenantList {
		list = append(list, ResolvedTenant{
			ID: t.ID, Origin: t.Origin(), KeyFile: t.KeyFile, Enabled: t.Enabled,
			PublishAuth: c.publishAuthOf(t), PublishSecretFile: t.PublishSecretFile,
		})
	}
	return list
}

func (c Config) publishAuthOf(t Tenant) string {
	switch {
	case c.Server.CloudMode:
		return ""
	case t.PublishAuth == "":
		return PublishAuthNetwork
	}
	return t.PublishAuth
}
