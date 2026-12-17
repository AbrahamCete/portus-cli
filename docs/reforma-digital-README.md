# portus-cli

[portus-cli](https://github.com/AbrahamCete/portus-cli), de AbrahamCete (MIT): consulta del estado
del mar, mareas, predicción horaria de oleaje (72 h) y boyas oceanográficas de España desde la
terminal a partir de Puertos del Estado (Portus y SIMO), con salida JSON y códigos de salida
estables. Incluye catálogo de 48 puertos, 241 localidades y 627 playas (`places`), estado actual
(`status`), previsión diaria con pleamares y bajamares (`forecast`), oleaje y viento horario
(`hourly`), red de boyas y mareógrafos (`stations`, `station`) y servidor MCP (`mcp`). Es un binario
de Go sin dependencias externas para Linux, macOS y Windows; para usarlo en local, sigue su README.

No necesita cuenta ni clave de API y no guarda sesiones, cookies ni ficheros en la máquina. Solo
lee: ninguna orden modifica ni reserva nada. Tampoco instala servicios en segundo plano ni abre
navegadores, bloquea redirecciones cross-origin o downgrade HTTPS→HTTP, y nunca intenta saltarse
CAPTCHAs ni protecciones anti-bot.

`portus mcp` sirve un servidor MCP por stdio con seis herramientas de solo lectura
(`readOnlyHint: true`, `destructiveHint: false`): `portus_search_places`, `portus_sea_state`,
`portus_daily_forecast`, `portus_hourly_waves`, `portus_list_stations` y
`portus_station_observation`. Un agente lo arranca en local con
`{"command": "portus", "args": ["mcp"]}`.

## Límites y fuente de datos

- Usa los endpoints públicos JSON de Puertos del Estado (`https://portus.puertos.es/portussvr/api` y
  `https://movil.puertos.es/simo`), que no cuentan con un contrato de API versionada estable y
  pueden cambiar sin aviso.
- Nunca fabrica ceros ante sensores ausentes (`"None"`, `null` o vacío), omite segundas mareas
  inexistentes en el Mediterráneo (`date: "0"`), descarta parámetros marcados con avería
  (`averia: true`) y aplica el escalado oficial `valor / factor` en observaciones de estaciones.
- Cuando un nombre coincide con varias ubicaciones (por ejemplo, `Barcelona` como puerto y como
  localidad), devuelve error explícito de ambigüedad (código de salida `3`) con los candidatos y sus
  identificadores en lugar de adivinar.
- Ante errores transitorios `5xx`/red reintenta como máximo una vez dentro del presupuesto de
  tiempo; ante `403` o `429` clasifica en cabeceras y se detiene inmediatamente sin reintentar.
- Los datos proceden de Puertos del Estado (Ministerio de Transportes y Movilidad Sostenible).

## Solapes

No hay otro servidor de Puertos del Estado, estado del mar, mareas ni boyas oceanográficas en
`packages/`.

## Al mover `upstream/`

`upstream/` tiene portus-cli en el último commit revisado. Lo que instala cada persona lo decide su
README, así que fusionar una PR que mueve `upstream/` no cambia nada para quien la usa. Al revisar
un bump de Dependabot, comprueba que `listTools()` en `internal/mcp/server.go` mantiene solo
herramientas de solo lectura y que `go.mod` sigue sin dependencias inesperadas.
