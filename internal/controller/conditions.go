/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// maxConditionMessage is the CRD's limit on a condition message.
const maxConditionMessage = 32768

// capMessages cuts messages the API server would refuse, which fails the whole status write.
func capMessages(conditions []metav1.Condition) {
	for i := range conditions {
		if m := conditions[i].Message; len(m) > maxConditionMessage {
			conditions[i].Message = strings.ToValidUTF8(m[:maxConditionMessage], "")
		}
	}
}
