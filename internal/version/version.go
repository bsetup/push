package version

var Version string

func String() string {
	if Version == "" {
		return "dev"
	}
	return Version
}
