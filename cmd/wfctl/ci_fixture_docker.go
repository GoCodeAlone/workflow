package main

// Planning and acquisition share the same fixed image, loopback port and
// bounded replacement for each image's data volume.
func ciFixtureTemplate(service string) (ciFixtureSpec, bool) {
	s := ciFixtureSpec{Service: service}
	switch service {
	case "postgres":
		s.Image, s.Port, s.Mount, s.Size = "postgres:16-alpine", "5432", "/var/lib/postgresql/data", "256m"
	case "redis":
		s.Image, s.Port, s.Mount, s.Size = "redis:7-alpine", "6379", "/data", "64m"
	case "mysql":
		s.Image, s.Port, s.Mount, s.Size = "mysql:8", "3306", "/var/lib/mysql", "512m"
	default:
		return ciFixtureSpec{}, false
	}
	return s, true
}
