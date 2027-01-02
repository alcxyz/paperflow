package fileops

var renames = map[string]func(src, dst entry, last lastCheck) error{"renameNew": renameNew, "newIdentity": renameWithNewIdentity}

func addPipe(map[string]func(path string) error) {} // not in a directory
