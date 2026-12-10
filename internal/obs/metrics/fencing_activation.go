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

package metrics

import "github.com/prometheus/client_golang/prometheus"

// fencingActivationIncompleteHosts counts the hosts in fencing mode whose
// activation run at the manager term's epoch has not read every inherited
// page yet (host-scoped fencing, development builds): nothing is sent to them
// at grant version 3 meanwhile.
var fencingActivationIncompleteHosts = registerer.NewGauge(prometheus.GaugeOpts{
	Name: "virtrigaud_fencing_activation_incomplete_hosts",
	Help: "Hosts in fencing mode whose activation run at the manager term's epoch is not complete (nothing is sent to them at grant version 3).",
})

// fencingActivationIncompleteOldestSeconds is how long the oldest incomplete
// activation run has been incomplete.
var fencingActivationIncompleteOldestSeconds = registerer.NewGauge(prometheus.GaugeOpts{
	Name: "virtrigaud_fencing_activation_incomplete_oldest_seconds",
	Help: "Seconds the oldest incomplete activation run of a host in fencing mode has been incomplete (0: none).",
})

// SetFencingActivationIncomplete records how many hosts have an incomplete
// activation run and how long the oldest has been incomplete.
func SetFencingActivationIncomplete(hosts int, oldestSeconds float64) {
	fencingActivationIncompleteHosts.Set(float64(hosts))
	fencingActivationIncompleteOldestSeconds.Set(oldestSeconds)
}

// fencingClockCorroborationOverdueHosts counts the hosts in fencing mode
// whose clock floor has gone without a fresh, agreeing corroboration for
// three hours (the ClockCorroborationOverdue condition): the host reports
// the overdue alarm, or the manager's last applied time synchronisation of
// it is that old.
var fencingClockCorroborationOverdueHosts = registerer.NewGauge(prometheus.GaugeOpts{
	Name: "virtrigaud_fencing_clock_corroboration_overdue_hosts",
	Help: "Hosts in fencing mode whose clock floor has not been corroborated for three hours (ClockCorroborationOverdue).",
})

// SetFencingClockCorroborationOverdue records how many hosts are in the
// ClockCorroborationOverdue condition.
func SetFencingClockCorroborationOverdue(hosts int) {
	fencingClockCorroborationOverdueHosts.Set(float64(hosts))
}

// fencingIssuerRecordAnomalies counts the authority issuer entries the last
// certified-generation computation ignored: an issuer without an anchor
// certificate, a certificate whose digest differs from the one the
// authority log recorded, an issuer missing from the custody issuer record,
// or a certified generation beyond the margin above the highest certified
// one (IssuerRecordAnomaly).
var fencingIssuerRecordAnomalies = registerer.NewGauge(prometheus.GaugeOpts{
	Name: "virtrigaud_fencing_issuer_record_anomalies",
	Help: "Authority issuer entries ignored by the last certified-generation computation (IssuerRecordAnomaly).",
})

// SetFencingIssuerRecordAnomalies records how many issuer entries the last
// certified-generation computation ignored.
func SetFencingIssuerRecordAnomalies(n int) {
	fencingIssuerRecordAnomalies.Set(float64(n))
}
