package gke

import (
	"cmp"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

func hostnamesOf(env registry.StackEnvironment, d ir.ResolvedDeployable, cfg *workloadSettings) []any {
	if len(cfg.Hostnames) > 0 {
		return cfg.Hostnames
	}
	if host := hostnameOf(env, d); host != nil {
		return []any{host}
	}
	return nil
}

func lowerProbe(m *probeSettings, defaultPort any) map[string]any {
	out := map[string]any{}
	if h := m.HTTPGet; h != nil && h.Path != "" {
		hg := map[string]any{"path": h.Path}
		if h.Port != nil && h.Port != "" {
			hg["port"] = h.Port
		} else if defaultPort != nil {
			hg["port"] = defaultPort
		}
		if h.Scheme != "" {
			hg["scheme"] = h.Scheme
		}
		out["httpGet"] = hg
	}
	if g := m.GRPC; g != nil && g.Port > 0 {
		grpc := map[string]any{"port": g.Port}
		if g.Service != nil {
			grpc["service"] = *g.Service
		}
		out["grpc"] = grpc
	}
	if e := m.Exec; e != nil && len(e.Command) > 0 {
		out["exec"] = map[string]any{"command": e.Command}
	}
	if t := m.TCPSocket; t != nil && t.Port != nil && t.Port != "" {
		out["tcpSocket"] = map[string]any{"port": t.Port}
	}
	if len(out) == 0 {
		return nil
	}
	for key, p := range map[string]*int{
		"initialDelaySeconds": m.InitialDelaySeconds,
		"periodSeconds":       m.PeriodSeconds,
		"timeoutSeconds":      m.TimeoutSeconds,
		"successThreshold":    m.SuccessThreshold,
		"failureThreshold":    m.FailureThreshold,
	} {
		if p != nil {
			out[key] = *p
		}
	}
	return out
}

func lowerAffinity(env registry.StackEnvironment, d ir.ResolvedDeployable, cfg *workloadSettings) map[string]any {
	aff := map[string]any{}
	if rawNA := cfg.NodeAffinity; len(rawNA) > 0 {
		var exprs []any
		for _, k := range slices.Sorted(maps.Keys(rawNA)) {
			vals := rawNA[k]
			if len(vals) == 0 {
				continue
			}
			exprs = append(exprs, map[string]any{
				"key":      k,
				"operator": "In",
				"values":   vals,
			})
		}
		if len(exprs) > 0 {
			aff["nodeAffinity"] = map[string]any{
				"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
					"nodeSelectorTerms": []any{map[string]any{
						"matchExpressions": exprs,
					}},
				},
			}
		}
	}
	if mode := cfg.PodAntiAffinity; mode != "" {
		topo := cmp.Or(cfg.PodAntiAffinityTopologyKey, "kubernetes.io/hostname")
		term := map[string]any{
			"labelSelector": map[string]any{"matchLabels": cfg.selectorOf(env, d)},
			"topologyKey":   topo,
		}
		switch mode {
		case "preferred":
			aff["podAntiAffinity"] = map[string]any{
				"preferredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{
					"weight":          100,
					"podAffinityTerm": term,
				}},
			}
		case "required":
			aff["podAntiAffinity"] = map[string]any{
				"requiredDuringSchedulingIgnoredDuringExecution": []any{term},
			}
		}
	}
	if len(aff) == 0 {
		return nil
	}
	return aff
}

func lowerHPAMetrics(cfg *workloadSettings) []any {
	if len(cfg.HPAMetrics) == 0 {
		return []any{map[string]any{
			"type": "Resource",
			"resource": map[string]any{
				"name": "cpu",
				"target": map[string]any{
					"type":               "Utilization",
					"averageUtilization": cmp.Or(cfg.TargetCPUUtilizationPercentage, 70),
				},
			},
		}}
	}
	var out []any
	for _, m := range cfg.HPAMetrics {
		switch m.Type {
		case "Resource":
			r := m.Resource
			if r == nil || r.Name == "" {
				continue
			}
			target := map[string]any{}
			if r.AverageUtilization != nil {
				target["type"] = "Utilization"
				target["averageUtilization"] = *r.AverageUtilization
			} else if r.AverageValue != "" {
				target["type"] = "AverageValue"
				target["averageValue"] = r.AverageValue
			} else {
				continue
			}
			out = append(out, map[string]any{
				"type":     "Resource",
				"resource": map[string]any{"name": r.Name, "target": target},
			})
		case "External":
			e := m.External
			if e == nil || e.Name == "" {
				continue
			}
			metric := map[string]any{"name": e.Name}
			if len(e.MatchLabels) > 0 {
				metric["selector"] = map[string]any{"matchLabels": e.MatchLabels}
			}
			target := map[string]any{}
			if e.AverageValue != "" {
				target["type"] = cmp.Or(e.TargetType, "AverageValue")
				target["averageValue"] = e.AverageValue
			} else if e.Value != "" {
				target["type"] = cmp.Or(e.TargetType, "Value")
				target["value"] = e.Value
			} else {
				continue
			}
			out = append(out, map[string]any{
				"type":     "External",
				"external": map[string]any{"metric": metric, "target": target},
			})
		case "Pods":
			p := m.Pods
			if p == nil || p.Name == "" || p.AverageValue == "" {
				continue
			}
			out = append(out, map[string]any{
				"type": "Pods",
				"pods": map[string]any{
					"metric": map[string]any{"name": p.Name},
					"target": map[string]any{"type": "AverageValue", "averageValue": p.AverageValue},
				},
			})
		}
	}
	return out
}

func lowerHPAScalingRules(m *scalingRules) map[string]any {
	if m == nil {
		return nil
	}
	out := map[string]any{}
	if m.StabilizationWindowSeconds != nil {
		out["stabilizationWindowSeconds"] = *m.StabilizationWindowSeconds
	}
	if m.SelectPolicy != "" {
		out["selectPolicy"] = m.SelectPolicy
	}
	var policies []any
	for _, p := range m.Policies {
		policies = append(policies, map[string]any{
			"type":          p.Type,
			"value":         p.Value,
			"periodSeconds": p.PeriodSeconds,
		})
	}
	if len(policies) > 0 {
		out["policies"] = policies
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func lowerHPABehavior(cfg *workloadSettings) map[string]any {
	b := cfg.HPABehavior
	if b == nil {
		return nil
	}
	out := map[string]any{}
	if r := lowerHPAScalingRules(b.ScaleUp); r != nil {
		out["scaleUp"] = r
	}
	if r := lowerHPAScalingRules(b.ScaleDown); r != nil {
		out["scaleDown"] = r
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func lowerNamespaceSelector(pm networkPeer) map[string]any {
	sel := map[string]any{}
	ml := map[string]any{}
	if pm.Namespace != "" {
		ml["kubernetes.io/metadata.name"] = pm.Namespace
	}
	maps.Copy(ml, pm.NamespaceLabels)
	if len(ml) > 0 {
		sel["matchLabels"] = ml
	}
	if len(pm.ExcludeNamespaces) > 0 {
		sel["matchExpressions"] = []any{map[string]any{
			"key":      "kubernetes.io/metadata.name",
			"operator": "NotIn",
			"values":   pm.ExcludeNamespaces,
		}}
	}
	if len(sel) == 0 {
		return nil
	}
	return sel
}

func lowerBackendPolicyDefault(m routeSettings) map[string]any {
	out := map[string]any{}
	if m.SecurityPolicy != "" {
		out["securityPolicy"] = m.SecurityPolicy
	}
	if m.BackendTimeoutSec > 0 {
		out["timeoutSec"] = m.BackendTimeoutSec
	}
	if m.BackendConnectionDrainingSec != nil {
		out["connectionDraining"] = map[string]any{"drainingTimeoutSec": *m.BackendConnectionDrainingSec}
	}
	if log := m.BackendLogging; log != nil && log.Enabled != nil {
		logCfg := map[string]any{"enabled": *log.Enabled}
		if log.SampleRate != nil {
			logCfg["sampleRate"] = *log.SampleRate
		}
		out["logging"] = logCfg
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func lowerHealthCheckHTTPConfig(port int, path, portSpec string) map[string]any {
	cfg := map[string]any{"requestPath": path}
	if portSpec == "USE_SERVING_PORT" {
		cfg["portSpecification"] = "USE_SERVING_PORT"
	} else {
		cfg["port"] = port
		if portSpec == "USE_FIXED_PORT" {
			cfg["portSpecification"] = "USE_FIXED_PORT"
		}
	}
	return cfg
}

func lowerPathMatches(m pathSettings) []any {
	var matches []any
	add := func(kind string, paths []string) {
		for _, path := range paths {
			if path != "" {
				matches = append(matches, map[string]any{"path": map[string]any{"type": kind, "value": path}})
			}
		}
	}
	add("Exact", m.ExactPaths)
	add("PathPrefix", m.PathPrefixes)
	if len(matches) == 0 {
		add("PathPrefix", []string{"/"})
	}
	return matches
}

func lowerHTTPRouteRules(env registry.StackEnvironment, m extraRoute, defaultSvcName any, defaultSvcPort int) []any {
	if len(m.Rules) == 0 {
		return []any{map[string]any{
			"matches": lowerPathMatches(m.pathSettings),
			"backendRefs": []any{map[string]any{
				"name": defaultSvcName,
				"port": defaultSvcPort,
			}},
		}}
	}
	var rules []any
	for _, rm := range m.Rules {
		rule := map[string]any{
			"matches": lowerPathMatches(rm.pathSettings),
		}
		var filters []any
		isRedirect := false
		if rawRewrite := rm.URLRewrite; rawRewrite != nil {
			if rwType := rawRewrite.Type; rwType != "" {
				pathCfg := map[string]any{"type": rwType}
				if fp := rawRewrite.ReplaceFullPath; fp != "" {
					pathCfg["replaceFullPath"] = fp
				}
				if pm := rawRewrite.ReplacePrefixMatch; pm != "" {
					pathCfg["replacePrefixMatch"] = pm
				}
				filters = append(filters, map[string]any{
					"type":       "URLRewrite",
					"urlRewrite": map[string]any{"path": pathCfg},
				})
			}
		}
		if rawRedir := rm.RequestRedirect; rawRedir != nil {
			redirCfg := map[string]any{}
			if scheme := rawRedir.Scheme; scheme != "" {
				redirCfg["scheme"] = scheme
			}
			if host := rawRedir.Hostname; host != "" {
				redirCfg["hostname"] = host
			}
			if rawRedir.StatusCode != nil {
				redirCfg["statusCode"] = *rawRedir.StatusCode
			}
			if len(redirCfg) > 0 {
				filters = append(filters, map[string]any{
					"type":            "RequestRedirect",
					"requestRedirect": redirCfg,
				})
				isRedirect = true
			}
		}
		if len(filters) > 0 {
			rule["filters"] = filters
		}
		if !isRedirect {
			var backends []any
			for _, bm := range rm.Backends {
				svcName := defaultSvcName
				if sn := bm.ServiceName; sn != "" {
					svcName = resname.Suffixed(env, sn, "-")
				}
				bPort := defaultSvcPort
				if bp := bm.Port; bp >= 1 {
					bPort = bp
				}
				bRef := map[string]any{"name": svcName, "port": bPort}
				if bm.Weight != nil {
					bRef["weight"] = *bm.Weight
				}
				backends = append(backends, bRef)
			}
			if len(backends) == 0 {
				backends = []any{map[string]any{"name": defaultSvcName, "port": defaultSvcPort}}
			}
			rule["backendRefs"] = backends
		}
		rules = append(rules, rule)
	}
	return rules
}

func lowerExtraRoutes(
	env registry.StackEnvironment,
	v values,
	d ir.ResolvedDeployable,
	cfg *workloadSettings,
	containerPort int,
	primaryPortName string,
	primarySvcName any,
	primarySvcPort int,
	defaultHCPath string,
) []*ir.Resource {
	var out []*ir.Resource
	createdServices := map[string]string{}
	for _, em := range cfg.ExtraRoutes {
		rName := em.Name
		if rName == "" {
			continue
		}
		rSlug := legacyName(rName)
		routeFullName := resname.Suffixed(env, rName, "-")

		targetSvcName := primarySvcName
		targetSvcNodeID := d.Name + ".service"
		targetSvcPort := primarySvcPort
		if sp := em.ServicePort; sp >= 1 {
			targetSvcPort = sp
		}

		if extraSvcBase := em.ServiceName; extraSvcBase != "" {
			svcFullName := resname.Suffixed(env, extraSvcBase, "-")
			targetSvcName = svcFullName
			if existingNodeID, exists := createdServices[extraSvcBase]; exists {
				targetSvcNodeID = existingNodeID
			} else {
				svcSlug := legacyName(extraSvcBase)
				svcNodeID := d.Name + ".extra-service." + svcSlug
				createdServices[extraSvcBase] = svcNodeID
				targetSvcNodeID = svcNodeID
				svcPortName := cmp.Or(em.ServicePortName, primaryPortName)
				svcPortEntry := map[string]any{
					"name":       svcPortName,
					"port":       targetSvcPort,
					"targetPort": primaryPortName,
					"protocol":   "TCP",
				}
				if ap := em.ServiceAppProtocol; ap != "" {
					svcPortEntry["appProtocol"] = ap
				}
				out = append(out, &ir.Resource{
					ID:   svcNodeID,
					Type: kubernetes.TypeService,
					Properties: map[string]any{
						"metadata": cfg.metadataOf(env, v, d, svcFullName),
						"spec": map[string]any{
							"type":     "ClusterIP",
							"selector": cfg.selectorOf(env, d),
							"ports":    []any{svcPortEntry},
						},
					},
				})
			}

			if hcPath := em.HealthCheckPath; hcPath != "" || em.HealthCheckPortSpecification != "" {
				if hcPath == "" {
					hcPath = defaultHCPath
				}
				hcPortSpec := em.HealthCheckPortSpecification
				out = append(out, &ir.Resource{
					ID:        d.Name + ".extra-hc." + rSlug,
					Type:      TypeConfigGroup,
					Phase:     ir.PhaseExposure,
					DependsOn: []string{targetSvcNodeID},
					Properties: map[string]any{
						"objs": []any{map[string]any{
							"apiVersion": "networking.gke.io/v1",
							"kind":       "HealthCheckPolicy",
							"metadata":   cfg.metadataOf(env, v, d, resname.Join(targetSvcName, "-hc")),
							"spec": map[string]any{
								"default": map[string]any{
									"checkIntervalSec":   10,
									"timeoutSec":         5,
									"healthyThreshold":   1,
									"unhealthyThreshold": 3,
									"config": map[string]any{
										"type":            "HTTP",
										"httpHealthCheck": lowerHealthCheckHTTPConfig(containerPort, hcPath, hcPortSpec),
									},
								},
								"targetRef": map[string]any{
									"group": "",
									"kind":  "Service",
									"name":  targetSvcName,
								},
							},
						}},
					},
				})
			}

			if bpDefault := lowerBackendPolicyDefault(em.routeSettings); bpDefault != nil {
				out = append(out, &ir.Resource{
					ID:        d.Name + ".extra-bp." + rSlug,
					Type:      TypeConfigGroup,
					Phase:     ir.PhaseExposure,
					DependsOn: []string{targetSvcNodeID},
					Properties: map[string]any{
						"objs": []any{map[string]any{
							"apiVersion": "networking.gke.io/v1",
							"kind":       "GCPBackendPolicy",
							"metadata":   cfg.metadataOf(env, v, d, resname.Join(targetSvcName, "-bp")),
							"spec": map[string]any{
								"default": bpDefault,
								"targetRef": map[string]any{
									"group": "",
									"kind":  "Service",
									"name":  targetSvcName,
								},
							},
						}},
					},
				})
			}
		}

		parentRef := map[string]any{"name": v.gateway.name}
		if v.gateway.namespace != "" {
			parentRef["namespace"] = v.gateway.namespace
		}
		secName := v.gateway.sectionName
		if override := em.SectionName; override != "" {
			secName = override
		}
		if secName != "" {
			parentRef["sectionName"] = secName
		}

		routeSpec := map[string]any{
			"parentRefs": []any{parentRef},
			"rules":      lowerHTTPRouteRules(env, em, targetSvcName, targetSvcPort),
		}
		if hosts := em.Hostnames; len(hosts) > 0 {
			routeSpec["hostnames"] = hosts
		}
		out = append(out, &ir.Resource{
			ID:        d.Name + ".extra-route." + rSlug,
			Type:      TypeConfigGroup,
			Phase:     ir.PhaseExposure,
			DependsOn: []string{targetSvcNodeID},
			Properties: map[string]any{
				"objs": []any{map[string]any{
					"apiVersion": "gateway.networking.k8s.io/v1",
					"kind":       "HTTPRoute",
					"metadata":   cfg.metadataOf(env, v, d, routeFullName),
					"spec":       routeSpec,
				}},
			},
		})
	}
	return out
}
