# Relatório de caos

Última execução de `make chaos` (3 min, 150 runs, falhas em 30%, Postgres reiniciado a cada 45 s), em 2026-12-11, Windows 11, Postgres 17 no Docker.

```
==== Sinuelo chaos report ====
runs:            150  map[COMPLETED:150]
kills:           map[server:4 toolworker:13 worker:34]  (postgres restarts: 3)
recoveries:      29 runs taken over after a crash
unknown steps:   29, reconciled: map[completed:29]
model faults:    map[ok:538 overloaded:114 rate_limited:115]
effects:         314 distinct, faults map[ambiguous_500:35 ambiguous_timeout:27 not_processed:70 ok:313]
violations:      0
```

Como ler:

- **kills**: processos encerrados com `TerminateProcess` (equivale a `kill -9`), sem shutdown.
- **recoveries**: runs que outro worker assumiu depois que o dono morreu.
- **unknown steps**: chamadas não idempotentes cujo resultado ficou incerto (worker morto durante a chamada, 500 ou timeout depois do efeito). O runtime não repetiu nenhuma; o harness reconciliou cada uma consultando o sistema externo.
- **effects / faults**: `ambiguous_*` são falhas **depois** de o efeito acontecer, o caso mais perigoso para duplicação.
- **violations: 0**: journal sem buracos e igual às projeções, nenhum step concluído duas vezes, nenhum efeito não idempotente duplicado, leases e tasks consistentes, toda run terminada.

Para conferir que o verificador pega erros de verdade, `make chaos-sabotage` declara as tools não idempotentes como idempotentes; numa execução de 60 s ele acusou 6 efeitos duplicados e saiu com código 1.
