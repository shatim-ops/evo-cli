// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package pricing

// The Evolution DNS tariff bills both private and public zones by the day.
// Query volume is a separate tariff item and is unknown before creation.
const (
	dnsZoneDailyRub  = 1.098 // RUB per zone per day, including VAT
	dnsTariffDate    = "28.09.2026"
	dnsTariffVersion = "260918"
	SourceDNSZone    = "Evolution DNS tariff of " + dnsTariffDate + " (version " + dnsTariffVersion + "), with VAT (zone only). Queries to private zones are free"
)

// EstimateDNSZone converts the daily zone rate to a conventional 730-hour month.
func EstimateDNSZone() Estimate {
	return Estimate{
		Currency:        "RUB",
		DailyRub:        dnsZoneDailyRub,
		TotalMonthlyRub: round2(dnsZoneDailyRub * hoursPerMonth / 24),
		Source:          SourceDNSZone,
	}
}
