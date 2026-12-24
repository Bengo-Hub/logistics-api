package yearrecap

import "github.com/Bengo-Hub/httpware/recap"

// Wording of logistics' card keys. The shared commerce keys (best_month, busiest_hour and the
// rest) speak of sales, so deliveries have their own.
func init() {
	words := []struct {
		key    string
		en, sw recap.Copy
	}{
		{"logistics_deliveries", recap.Copy{Title: "Deliveries", Caption: "{display} deliveries reached their door."}, recap.Copy{Title: "Mizigo iliyofika", Caption: "Mizigo {display} ilifika mlangoni."}},
		{"logistics_on_time", recap.Copy{Title: "On time", Caption: "{display} of deliveries arrived on time."}, recap.Copy{Title: "Kwa wakati", Caption: "{display} ya mizigo ilifika kwa wakati."}},
		{"logistics_avg_time", recap.Copy{Title: "Average delivery time", Caption: "A delivery took {display} minutes on average."}, recap.Copy{Title: "Muda wa wastani", Caption: "Kila mzigo ulichukua dakika {display} kwa wastani."}},
		{"logistics_distance", recap.Copy{Title: "Distance covered", Caption: "{display} km on the road."}, recap.Copy{Title: "Umbali", Caption: "Kilomita {display} barabarani."}},
		{"logistics_top_zone", recap.Copy{Title: "Top zone", Caption: "{label} got the most deliveries: {display}."}, recap.Copy{Title: "Eneo bora", Caption: "{label} lilipata mizigo mingi zaidi: {display}."}},
		{"logistics_busiest_month", recap.Copy{Title: "Busiest month", Caption: "{label} had the most deliveries: {display}."}, recap.Copy{Title: "Mwezi wenye shughuli", Caption: "{label} ulikuwa na mizigo mingi zaidi: {display}."}},
		{"logistics_busiest_weekday", recap.Copy{Title: "Busiest day of the week", Caption: "{label} was the busiest day for deliveries."}, recap.Copy{Title: "Siku yenye shughuli", Caption: "{label} ndiyo siku yenye mizigo mingi zaidi."}},
		{"logistics_busiest_hour", recap.Copy{Title: "Busiest hour", Caption: "Most deliveries arrived between {label}."}, recap.Copy{Title: "Saa yenye shughuli", Caption: "Mizigo mingi ilifika kati ya {label}."}},
		{"logistics_riders", recap.Copy{Title: "Riders on the road", Caption: "{display} riders made deliveries."}, recap.Copy{Title: "Waendeshaji", Caption: "Waendeshaji {display} walifikisha mizigo."}},
		{"logistics_growth", recap.Copy{Title: "Against last year", Caption: "Deliveries were {change} than the same days last year."}, recap.Copy{Title: "Ukilinganisha na mwaka jana", Caption: "Mizigo ilikuwa {change} kuliko siku hizo mwaka jana."}},
		{"rider_deliveries", recap.Copy{Title: "Your deliveries", Caption: "You made {display} deliveries in {year}."}, recap.Copy{Title: "Mizigo yako", Caption: "Ulifikisha mizigo {display} mwaka {year}."}},
		{"rider_distance", recap.Copy{Title: "Your distance", Caption: "You rode {display} km."}, recap.Copy{Title: "Umbali wako", Caption: "Uliendesha kilomita {display}."}},
		{"rider_on_time", recap.Copy{Title: "On time", Caption: "{display} of your deliveries arrived on time."}, recap.Copy{Title: "Kwa wakati", Caption: "{display} ya mizigo yako ilifika kwa wakati."}},
		{"rider_rating", recap.Copy{Title: "Your rating", Caption: "Customers rated you {display} out of 5."}, recap.Copy{Title: "Alama zako", Caption: "Wateja walikupa alama {display} kati ya 5."}},
		{"rider_busiest_weekday", recap.Copy{Title: "Your busiest day", Caption: "{label} was your busiest day."}, recap.Copy{Title: "Siku yako yenye shughuli", Caption: "{label} ndiyo ilikuwa siku yako yenye shughuli nyingi."}},
	}
	for _, w := range words {
		recap.RegisterCopy(w.key, w.en, w.sw)
	}
}
