/*
Copyright 2026 Valkey Contributors.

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

package valkey

import "strconv"

func replicationInfo(replicaIPs ...string) map[string]string {
	info := map[string]string{"role": "master", "connected_slaves": strconv.Itoa(len(replicaIPs))}
	for i, ip := range replicaIPs {
		info["slave"+strconv.Itoa(i)] = "ip=" + ip + ",port=6379,state=online,offset=100,lag=0"
	}
	return info
}
