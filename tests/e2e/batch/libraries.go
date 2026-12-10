package batch

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// scaffoldLibraries are the libraries a scaffolded service resolves from Nexus
// on its first build. The Java templates depend on adhar-kit, the web ones on
// @adhar/ui; both are released by the adhar-libraries package's pipelines.
var scaffoldLibraries = []string{"adhar-kit", "adhar-ui"}

// libraryReleased reads the release PipelineRuns of one library (label
// adhar.io/library=<lib>) and says whether a release is in Nexus.
//
// A scaffold that starts before the release finished fails its first build
// with "Could not find artifact com.adhar.kit:…" — on AWS compute (2026-12-10)
// app-ci started six minutes before release-adhar-kit completed, and the
// suite then waited out its whole build budget on a run that could never
// succeed. So the harness waits for this before it scaffolds.
//
// pipelineExists says whether the library's release Pipeline is installed:
// with no runs and no Pipeline the library package is off, nothing will ever
// release it, and there is nothing to wait for.
func libraryReleased(lib string, runs []unstructured.Unstructured, pipelineExists bool) (done bool, why string) {
	if len(runs) == 0 {
		if !pipelineExists {
			return true, lib + ": no release pipeline installed"
		}
		return false, lib + ": no release run yet"
	}
	var seen []string
	for i := range runs {
		ok, cond := ConditionTrue(&runs[i], "Succeeded")
		if ok {
			return true, ""
		}
		seen = append(seen, runs[i].GetName()+" "+cond)
	}
	return false, fmt.Sprintf("%s: %s", lib, strings.Join(seen, "; "))
}
