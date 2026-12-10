// Сгенерировано Tools/gen_class_armor_sql.py — не редактировать вручную.
package main

var defaultClassArmor = map[string]map[string][]armorPart{
	"sm": {
		"tactical": {
			{"sm_tactical_chest", "armor"}, // Кираса тактического космодесантника
			{"sm_tactical_arms", "arms"}, // Наручи тактического космодесантника
			{"sm_tactical_legs", "legs"}, // Поножи тактического космодесантника
			{"sm_tactical_head", "head"}, // Шлем тактического космодесантника
			{"sm_tactical_shoulders", "shoulders"}, // Наплечники тактического космодесантника
			{"sm_tactical_backpack", "backpack"}, // Ранец тактического космодесантника
			{"sm_tactical_belt", "belt"}, // Пояс тактического космодесантника
		},
		"assault": {
			{"sm_assault_chest", "armor"}, // Кираса штурмовика
			{"sm_assault_arms", "arms"}, // Наручи штурмовика
			{"sm_assault_legs", "legs"}, // Поножи штурмовика
			{"sm_assault_head", "head"}, // Шлем штурмовика
			{"sm_assault_shoulders", "shoulders"}, // Наплечники штурмовика
			{"sm_assault_backpack", "backpack"}, // Ранец штурмовика
		},
		"devastator": {
			{"sm_devastator_chest", "armor"}, // Кираса разрушителя
			{"sm_devastator_arms", "arms"}, // Наручи разрушителя
			{"sm_devastator_legs", "legs"}, // Поножи разрушителя
			{"sm_devastator_head", "head"}, // Шлем разрушителя
			{"sm_devastator_shoulders", "shoulders"}, // Наплечники разрушителя
		},
		"apothecary": {
			{"sm_apothecary_chest", "armor"}, // Кираса апотекария
			{"sm_apothecary_arms", "arms"}, // Наручи апотекария
			{"sm_apothecary_legs", "legs"}, // Поножи апотекария
			{"sm_apothecary_head", "head"}, // Шлем апотекария
			{"sm_apothecary_shoulders", "shoulders"}, // Наплечники апотекария
		},
		"scout": {
			{"sm_scout_chest", "armor"}, // Кираса разведчика
			{"sm_scout_arms", "arms"}, // Наручи разведчика
			{"sm_scout_legs", "legs"}, // Поножи разведчика
			{"sm_scout_head", "head"}, // Шлем разведчика
			{"sm_scout_shoulders", "shoulders"}, // Наплечники разведчика
		},
		"psyker": {
			{"sm_psyker_chest", "armor"}, // Кираса библиотекаря
			{"sm_psyker_arms", "arms"}, // Наручи библиотекаря
			{"sm_psyker_legs", "legs"}, // Поножи библиотекаря
			{"sm_psyker_head", "head"}, // Шлем библиотекаря
			{"sm_psyker_shoulders", "shoulders"}, // Наплечники библиотекаря
		},
	},
	"chaos": {
		"tactical": {
			{"chaos_tactical_chest", "armor"}, // Кираса тактика Хаоса
			{"chaos_tactical_arms", "arms"}, // Наручи тактика Хаоса
			{"chaos_tactical_legs", "legs"}, // Поножи тактика Хаоса
			{"chaos_tactical_head", "head"}, // Шлем тактика Хаоса
			{"chaos_tactical_shoulders", "shoulders"}, // Наплечники тактика Хаоса
			{"chaos_tactical_belt", "belt"}, // Пояс тактика Хаоса
		},
		"assault": {
			{"chaos_assault_chest", "armor"}, // Кираса берсерка
			{"chaos_assault_arms", "arms"}, // Наручи берсерка
			{"chaos_assault_legs", "legs"}, // Поножи берсерка
			{"chaos_assault_head", "head"}, // Шлем берсерка
			{"chaos_assault_shoulders", "shoulders"}, // Наплечники берсерка
		},
		"devastator": {
			{"chaos_devastator_chest", "armor"}, // Кираса тяжёлого пехотинца Хаоса
			{"chaos_devastator_arms", "arms"}, // Наручи тяжёлого пехотинца Хаоса
			{"chaos_devastator_legs", "legs"}, // Поножи тяжёлого пехотинца Хаоса
			{"chaos_devastator_head", "head"}, // Шлем тяжёлого пехотинца Хаоса
			{"chaos_devastator_shoulders", "shoulders"}, // Наплечники тяжёлого пехотинца Хаоса
			{"chaos_devastator_belt", "belt"}, // Пояс тяжёлого пехотинца Хаоса
		},
		"apothecary": {
			{"chaos_apothecary_chest", "armor"}, // Кираса жреца Хаоса
			{"chaos_apothecary_arms", "arms"}, // Наручи жреца Хаоса
			{"chaos_apothecary_legs", "legs"}, // Поножи жреца Хаоса
			{"chaos_apothecary_head", "head"}, // Шлем жреца Хаоса
		},
		"scout": {
			{"chaos_scout_chest", "armor"}, // Кираса изгоя-снайпера
			{"chaos_scout_arms", "arms"}, // Наручи изгоя-снайпера
			{"chaos_scout_legs", "legs"}, // Поножи изгоя-снайпера
			{"chaos_scout_head", "head"}, // Шлем изгоя-снайпера
			{"chaos_scout_shoulders", "shoulders"}, // Наплечники изгоя-снайпера
		},
		"psyker": {
			{"chaos_psyker_chest", "armor"}, // Кираса варп-психика
			{"chaos_psyker_arms", "arms"}, // Наручи варп-психика
			{"chaos_psyker_legs", "legs"}, // Поножи варп-психика
			{"chaos_psyker_head", "head"}, // Шлем варп-психика
			{"chaos_psyker_shoulders", "shoulders"}, // Наплечники варп-психика
		},
	},
}
