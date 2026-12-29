package fileops

var renames = map[string]func(src, dst entry, last func() error) error{"renameNew": renameNew, "newIdentity": renameWithNewIdentity}

func addPipe(map[string]func(path string) error) {} // not in a directory
