// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package rule_test

import (
	"fmt"
	"time"

	"github.com/Bangoes/Image-spreader/eventscore/event"
	"github.com/Bangoes/Image-spreader/eventscore/rule"
)

func Example() {
	config, err := rule.Parse([]byte(`{
	  "scores": {"critical": 40},
	  "lists": {"quiet": ["payments", "identity"]},
	  "rules": [
	    {
	      "id": "shell",
	      "events": ["audit.request"],
	      "when": [{"field": "object.subresource", "is": "exec"}, {"field": "object.namespace", "is": "$quiet"}],
	      "severity": "critical",
	      "title": "Shell in {object.namespace}"
	    }
	  ]
	}`))
	if err != nil {
		panic(err)
	}
	rules, err := rule.Compile(config)
	if err != nil {
		panic(err)
	}
	engine := rule.NewEngine(rules, nil, time.Now)
	for _, namespace := range []string{"web", "payments"} {
		e := event.New("audit", "audit.request", time.Now(), event.Fields{"object.subresource": "exec", "object.namespace": namespace})
		for _, f := range engine.Handle(e) {
			fmt.Println(f.Title, f.Score)
		}
	}
	// Output: Shell in payments 40
}
