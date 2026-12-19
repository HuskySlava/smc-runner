package secret

import (
	"slices"
	"testing"
)

func TestStrip(t *testing.T) {
	in := []string{"PATH=/bin", "SMC_JIRA_TOKEN=x=y", "SMC_BITBUCKET_TOKEN=x=y", "SMC_JIRA_TOKEN_FILE=/f", "MY_SMC_JIRA_TOKEN=z", "EMPTY="}
	want := []string{"PATH=/bin", "SMC_JIRA_TOKEN_FILE=/f", "MY_SMC_JIRA_TOKEN=z", "EMPTY="}
	if got := Strip(in); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
