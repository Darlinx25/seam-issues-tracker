# Módulo Issues — estado y configuración

## Estado actual
- Módulo funcional sobre Seam 0.4.5 (overlay `seam-issues-tracker`, `main@6015afe`).
- Cubre canal app + QR público: FSM 8 estados, SLA, plantillas versionadas por tipo de activo, responsable, casos/merge, historial, fotos, notificaciones por correo y seguimiento público por token.
- Base 0.4.5 ya traía una instantánea intermedia; delta real de esta entrega: 20 archivos (8 modificados + 12 nuevos).

## Qué debe estar configurado
| Qué | Configuración | Si falta |
|---|---|---|
| xolu (obligatorio) | `XOLU_API_V2_ENABLED=true` (FSM). Recomendado `XOLU_BLOB_ENABLED=true` | Sin API v2 falla el alta (“Failed to initialize issue workflow”). Sin blobs no se guardan fotos/imagen QR |
| Seam | `SEAM_ENABLE_ISSUES=1` (o módulo habilitado por tenant) | El módulo no se monta |
| seam-2dcodes (opcional) | `./seam-2dcodes -addr :8090` + `features.qr_render_url` | No se renderiza la imagen del QR; código/landing funcionan |
| seam-comm (opcional) | `SEAM_COMM_LISTEN_ADDR=:8091 ./seam-comm` + `features.comms_url`/`features.comms_api_key` | No se envían correos; la transición igual se aplica (best-effort) |
| QR público | `features.qr_base_url` con host/IP público real | El QR escaneado abre un host equivocado |
| Datos demo | cargar `01-constructec` y luego `issues-01-constructec` | El seed de issues depende del base |

## Cuidado con
- `seam-comm` y `seam-2dcodes` usan `:8090` por defecto (colisión: mover comm a `:8091`).
- Errores de transición FSM se muestran con texto crudo de xolu (no localizado).
- `merge.sh` es bash y requiere `python3` (WSL/Git Bash en Windows). Scripts `fix_*.py`/`merge_locales.py` son idempotentes.
- No modificar código sin pedido; no inventar permisos `issues.*` (hoy gate por flag/admin/permisos existentes).

## Botón “Crear orden de trabajo” (work orders)
- **Dónde:** detalle de la incidencia (barra de acciones, `issues.go`).
- **Cuándo aparece:** `CanAct` **y** estado distinto de `closed/rejected/duplicate`.
- **`CanAct` exige:** no ser incidencia hija (`MasterID == 0`), pasar `canStartIssue` (si es QR anónima debe tener responsable asignado), usuario autenticado; y ser el responsable asignado (o no haber responsable) o admin.
- **Qué hace:** NO crea la OT. Es un link a `/workorders/new?issue_id=<id>` que precarga el contexto en el alta de OT. La OT se crea en Workorders; el nº/estado no vuelve automáticamente a la incidencia.
- **Depende de:** módulo Workorders disponible y que el usuario tenga acceso a su alta.

## Requerimientos: pedido vs realizado (y por qué)
| Requerimiento pedido | Implementación real | Estado | Por qué |
|---|---|---|---|
| Ciclo de vida 8 estados + FSM | 1 `machine_def` (`seam_issue_lifecycle`) + 1 máquina por issue; estado denormalizado en `issues` | Hecho | xolu gobierna transiciones; denormalizar permite filtrar por OQL sin N lecturas |
| Alta app con activo/categoría/SLA | Activo obligatorio; categoría copiada (`Alta/Media/Baja`→`critico/normal`); SLA 1ra respuesta + resolución | Hecho | Copiar congela el SLA; mapear valores reales evita bug silencioso (`High` nunca matchea) |
| Responsable / triaje | Asignar triaja; permisos por rol/relación; QR anónima exige asignar antes de iniciar | Hecho | Evita trabajo sin dueño en reportes anónimos |
| Rechazo con motivo / merge / casos | Motivo obligatorio; merge a canónico; caso madre propaga cierre/asignación a hijas | Hecho | Trazabilidad y coherencia de casos |
| Historial auditable | `GetMachineHistory` mapeado en detalle (actor, fecha, transición) | Hecho | Una sola fuente (la máquina); evita duplicar `audit_log` |
| Listado con filtros/búsqueda | Tarjetas + filtros server-side, búsqueda, orden, paginación, URL como estado | Hecho (UX parcial) | Se mantuvo UI de tarjetas; no se migró a `ListPage`/`ListTable` |
| Canal QR anónimo + seguimiento | Código por activo, landing, reporte anónimo, token opaco 128-bit `/track/{token}`, caduca 2 días tras primer cierre | Hecho | Token evita enumerar IDs; caducidad limita exposición |
| Notificaciones al reportante | Email opt-in, `notify_email` congelado, envío post-`Patch` (best-effort), textos en 4 locales | Hecho (POC) | No revertir negocio por fallo de correo; email congelado sirve para anónimos |
| Plantillas versionadas + SLA por plantilla | Versión inmutable, asignación por tipo de activo, override de SLA; campos/fotos | Hecho (subconjunto) | Cubre app/QR sin meter motor de reglas completo |
| Botón crear OT | Link a `/workorders/new?issue_id=` (precarga contexto) | Hecho (traspaso) | No duplicar lógica de creación/plantillas de OT |
| i18n 4 locales | 127 claves propias; 2.912 claves por locale, en paridad | Hecho | Convención del producto |

## Falta por implementar
- **Iteración 2:** motor de reglas IF/THEN (hoy plantilla por tipo de activo); plantillas dinámicas completas (borrador/publicar/rollback, por canal/contexto); SLA con calendario/feriados/recordatorios/escalado.
- **Iteración 3:** canal API/MCP; RBAC `issues.*`.
- **Endurecimiento:** rate limiting/captcha en QR; reenvío/extensión del enlace de seguimiento.
- **Notificaciones:** SMS/WhatsApp reales (hoy simulados en seam-comm), cola/reintentos, historial de notificaciones en el detalle.
- **Integración OT:** devolver nº/estado de OT a la incidencia (hoy solo traspaso).
- **Deuda:** errores FSM no localizados (`WalkError` crudo); 2 tests de export de locales rotos por formateo; seed OT plantillas/acciones incompatible; migrar listado a tabla si escala.
