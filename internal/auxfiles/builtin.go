package auxfiles

// PowerlineScript is relative to both the host and guest homes.
const PowerlineScript = ".agy-powerline/statusline.js"

type BuiltinFile struct {
	Integration string
	CLI         string // empty applies to all managed sessions
	Guest       string
}

func (f BuiltinFile) Host() string { return "~/" + f.Guest }

func BuiltinFiles() []BuiltinFile {
	return []BuiltinFile{
		{Integration: "ccstatusline", Guest: ".config/ccstatusline/settings.json"},
		{Integration: "agy-powerline", CLI: "agy", Guest: PowerlineScript},
		{Integration: "agy-powerline", CLI: "agy", Guest: ".agy-powerline/statusline.config.json"},
	}
}
