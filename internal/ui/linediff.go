package ui

// LineDiff is every line of was and now in order: two spaces before a line both hold, "- " before
// one only was holds and "+ " before one only now holds, with the number of each. The lines both
// hold are a longest common subsequence, so a changed sentence shows as that line and no other.
func LineDiff(was, now []string) (out []string, removed, added int) {
	for len(was) > 0 && len(now) > 0 && was[0] == now[0] {
		out = append(out, "  "+was[0])
		was, now = was[1:], now[1:]
	}
	// common[i][j] is how many lines was[i:] and now[j:] hold in common, in order.
	common := make([][]int, len(was)+1)
	for i := range common {
		common[i] = make([]int, len(now)+1)
	}
	for i := len(was) - 1; i >= 0; i-- {
		for j := len(now) - 1; j >= 0; j-- {
			if was[i] == now[j] {
				common[i][j] = common[i+1][j+1] + 1
			} else {
				common[i][j] = max(common[i+1][j], common[i][j+1])
			}
		}
	}
	i, j := 0, 0
	for i < len(was) || j < len(now) {
		switch {
		case i < len(was) && j < len(now) && was[i] == now[j]:
			out = append(out, "  "+was[i])
			i, j = i+1, j+1
		case i < len(was) && (j == len(now) || common[i+1][j] >= common[i][j+1]):
			out = append(out, "- "+was[i])
			i, removed = i+1, removed+1
		default:
			out = append(out, "+ "+now[j])
			j, added = j+1, added+1
		}
	}
	return out, removed, added
}
