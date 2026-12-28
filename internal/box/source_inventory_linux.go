package box

// A Linux leaf bind mount can change without changing its parent.
type directoryStamp struct{}

func useDirectoryListings(string) bool                       { return false }
func readDirectoryStamp(string, fileIdentity) directoryStamp { return directoryStamp{} }
