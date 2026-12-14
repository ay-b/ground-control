package artifacts

import "time"

// SiteFile is a live file of a class that is on the Docs site.
type SiteFile struct {
	Class, Name, Key string
	Size             int64
	Created          time.Time
}

// SiteFiles returns the live files of the agent's site classes, one for each class and name: the newest upload wins.
func (s *Service) SiteFiles(slug string) ([]SiteFile, error) {
	classes, err := s.ClassSpecs(slug)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query("SELECT class, name, key, size, created FROM artifacts WHERE agent = ? AND expires > ? ORDER BY id DESC",
		slug, s.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	var out []SiteFile
	for rows.Next() {
		var f SiteFile
		var created int64
		if err := rows.Scan(&f.Class, &f.Name, &f.Key, &f.Size, &created); err != nil {
			return nil, err
		}
		if !classes[f.Class].Site || seen[f.Class+"/"+f.Name] {
			continue
		}
		seen[f.Class+"/"+f.Name] = true
		f.Created = time.UnixMilli(created)
		out = append(out, f)
	}
	return out, rows.Err()
}

// SiteSlugs lists the agents that have at least one site class.
func (s *Service) SiteSlugs() ([]string, error) {
	rows, err := s.DB.Query("SELECT agent, text FROM artifact_classes ORDER BY agent")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var slug, text string
		if err := rows.Scan(&slug, &text); err != nil {
			return nil, err
		}
		specs, perr := ParseClassSpecs(text)
		if perr != nil {
			continue
		}
		for _, c := range specs {
			if c.Site {
				out = append(out, slug)
				break
			}
		}
	}
	return out, rows.Err()
}
