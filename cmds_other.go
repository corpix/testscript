//go:build !(unix || windows)

package testscript

func isETXTBSY(err error) bool {
	return false
}
