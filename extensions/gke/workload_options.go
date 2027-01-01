package gke

import (
	"maps"
	"slices"

	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/resname"
)

func hostnamesOf(env registry.StackEnvironment, d ir.ResolvedDeployable) []any {
	if hosts, ok := settingStringSlice(d.Settings, "hostnames"); ok && len(hosts) > 0 {
		return hosts
	}
	if host := hostnameOf(env, d); host != nil {
		return []any{host}
	}
	return nil
}

func primaryPortNameOf(d ir.ResolvedDeployable) string {
	return settingString(d.Settings, "portName", "http")
}

func lowerProbe(m map[string]any, defaultPort any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	out := map[string]any{}
	if rawHTTP, ok := m["httpGet"].(map[string]any); ok {
		path, _ := rawHTTP["path"].(string)
		if path != "" {
			hg := map[string]any{"path": path}
			if p, ok := rawHTTP["port"]; ok && p != nil && p != "" {
				hg["port"] = p
			} else if defaultPort != nil {
				hg["port"] = defaultPort
			}
			if scheme, ok := rawHTTP["scheme"].(string); ok && scheme != "" {
				hg["scheme"] = scheme
			}
			out["httpGet"] = hg
		}
	}
	if rawGRPC, ok := m["grpc"].(map[string]any); ok {
		if p, ok := settingInt(rawGRPC, "port"); ok && p >= 1 {
			grpc := map[string]any{"port": p}
			if svc, ok := rawGRPC["service"].(string); ok {
				grpc["service"] = svc
			}
			out["grpc"] = grpc
		}
	}
	if rawExec, ok := m["exec"].(map[string]any); ok {
		if cmds, ok := settingStringSlice(rawExec, "command"); ok && len(cmds) > 0 {
			out["exec"] = map[string]any{"command": cmds}
		}
	}
	if rawTCP, ok := m["tcpSocket"].(map[string]any); ok {
		if p, ok := rawTCP["port"]; ok && p != nil && p != "" {
			out["tcpSocket"] = map[string]any{"port": p}
		}
	}
	if len(out) == 0 {
		return nil
	}
	for _, k := range []string{"initialDelaySeconds", "periodSeconds", "timeoutSeconds", "successThreshold", "failureThreshold"} {
		if n, ok := settingInt(m, k); ok {
			out[k] = n
		}
	}
	return out
}

func lowerAffinity(env registry.StackEnvironment, d ir.ResolvedDeployable) map[string]any {
	aff := map[string]any{}
	if rawNA, ok := d.Settings["nodeAffinity"].(map[string]any); ok && len(rawNA) > 0 {
		var exprs []any
		for _, k := range slices.Sorted(maps.Keys(rawNA)) {
			vals, ok := settingStringSlice(rawNA, k)
			if !ok || len(vals) == 0 {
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
	if mode, ok := d.Settings["podAntiAffinity"].(string); ok && mode != "" {
		topo := settingString(d.Settings, "podAntiAffinityTopologyKey", "kubernetes.io/hostname")
		term := map[string]any{
			"labelSelector": map[string]any{"matchLabels": selectorOf(env, d)},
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

func lowerHPAMetrics(d ir.ResolvedDeployable) []any {
	rawMetrics, ok := d.Settings["hpaMetrics"].([]any)
	if !ok || len(rawMetrics) == 0 {
		cpuTarget := any(70)
		if c, ok := d.Settings["targetCPUUtilizationPercentage"]; ok {
			cpuTarget = c
		}
		return []any{map[string]any{
			"type": "Resource",
			"resource": map[string]any{
				"name": "cpu",
				"target": map[string]any{
					"type":               "Utilization",
					"averageUtilization": cpuTarget,
				},
			},
		}}
	}
	var out []any
	for _, item := range rawMetrics {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		mType, _ := m["type"].(string)
		switch mType {
		case "Resource":
			rm, ok := m["resource"].(map[string]any)
			if !ok {
				continue
			}
			rName, _ := rm["name"].(string)
			if rName == "" {
				continue
			}
			target := map[string]any{}
			if avgUtil, ok := settingInt(rm, "averageUtilization"); ok {
				target["type"] = "Utilization"
				target["averageUtilization"] = avgUtil
			} else if avgVal, ok := rm["averageValue"].(string); ok && avgVal != "" {
				target["type"] = "AverageValue"
				target["averageValue"] = avgVal
			} else {
				continue
			}
			out = append(out, map[string]any{
				"type": "Resource",
				"resource": map[string]any{
					"name":   rName,
					"target": target,
				},
			})
		case "External":
			em, ok := m["external"].(map[string]any)
			if !ok {
				continue
			}
			eName, _ := em["name"].(string)
			if eName == "" {
				continue
			}
			metricObj := map[string]any{"name": eName}
			if rawLabels, ok := em["matchLabels"].(map[string]any); ok && len(rawLabels) > 0 {
				ml := map[string]any{}
				for _, k := range slices.Sorted(maps.Keys(rawLabels)) {
					if v, ok := rawLabels[k].(string); ok {
						ml[k] = v
					}
				}
				if len(ml) > 0 {
					metricObj["selector"] = map[string]any{"matchLabels": ml}
				}
			}
			target := map[string]any{}
			tType, _ := em["targetType"].(string)
			if avgVal, ok := em["averageValue"].(string); ok && avgVal != "" {
				if tType == "" {
					tType = "AverageValue"
				}
				target["type"] = tType
				target["averageValue"] = avgVal
			} else if val, ok := em["value"].(string); ok && val != "" {
				if tType == "" {
					tType = "Value"
				}
				target["type"] = tType
				target["value"] = val
			} else {
				continue
			}
			out = append(out, map[string]any{
				"type": "External",
				"external": map[string]any{
					"metric": metricObj,
					"target": target,
				},
			})
		case "Pods":
			pm, ok := m["pods"].(map[string]any)
			if !ok {
				continue
			}
			pName, _ := pm["name"].(string)
			avgVal, _ := pm["averageValue"].(string)
			if pName == "" || avgVal == "" {
				continue
			}
			out = append(out, map[string]any{
				"type": "Pods",
				"pods": map[string]any{
					"metric": map[string]any{"name": pName},
					"target": map[string]any{
						"type":         "AverageValue",
						"averageValue": avgVal,
					},
				},
			})
		}
	}
	return out
}

func lowerHPAScalingRules(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	out := map[string]any{}
	if win, ok := settingInt(m, "stabilizationWindowSeconds"); ok {
		out["stabilizationWindowSeconds"] = win
	}
	if sel, ok := m["selectPolicy"].(string); ok && sel != "" {
		out["selectPolicy"] = sel
	}
	if rawPolicies, ok := m["policies"].([]any); ok && len(rawPolicies) > 0 {
		var policies []any
		for _, item := range rawPolicies {
			pm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			pType, _ := pm["type"].(string)
			val, hasVal := settingInt(pm, "value")
			period, hasPeriod := settingInt(pm, "periodSeconds")
			if pType == "" || !hasVal || !hasPeriod {
				continue
			}
			policies = append(policies, map[string]any{
				"type":          pType,
				"value":         val,
				"periodSeconds": period,
			})
		}
		if len(policies) > 0 {
			out["policies"] = policies
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func lowerHPABehavior(d ir.ResolvedDeployable) map[string]any {
	raw, ok := d.Settings["hpaBehavior"].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := map[string]any{}
	if up, ok := raw["scaleUp"].(map[string]any); ok {
		if r := lowerHPAScalingRules(up); r != nil {
			out["scaleUp"] = r
		}
	}
	if down, ok := raw["scaleDown"].(map[string]any); ok {
		if r := lowerHPAScalingRules(down); r != nil {
			out["scaleDown"] = r
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func lowerNamespaceSelector(pm map[string]any) map[string]any {
	sel := map[string]any{}
	ml := map[string]any{}
	if ns, ok := pm["namespace"].(string); ok && ns != "" {
		ml["kubernetes.io/metadata.name"] = ns
	}
	if rawLabels, ok := pm["namespaceLabels"].(map[string]any); ok && len(rawLabels) > 0 {
		for _, k := range slices.Sorted(maps.Keys(rawLabels)) {
			if v, ok := rawLabels[k].(string); ok {
				ml[k] = v
			}
		}
	}
	if len(ml) > 0 {
		sel["matchLabels"] = ml
	}
	if excludes, ok := settingStringSlice(pm, "excludeNamespaces"); ok && len(excludes) > 0 {
		sel["matchExpressions"] = []any{map[string]any{
			"key":      "kubernetes.io/metadata.name",
			"operator": "NotIn",
			"values":   excludes,
		}}
	}
	if len(sel) == 0 {
		return nil
	}
	return sel
}

func lowerBackendPolicyDefault(m map[string]any) map[string]any {
	bpDefault := map[string]any{}
	if secPolicy, ok := m["securityPolicy"].(string); ok && secPolicy != "" {
		bpDefault["securityPolicy"] = secPolicy
	}
	if timeoutSec, ok := settingInt(m, "backendTimeoutSec"); ok && timeoutSec > 0 {
		bpDefault["timeoutSec"] = timeoutSec
	}
	if drainSec, ok := settingInt(m, "backendConnectionDrainingSec"); ok {
		bpDefault["connectionDraining"] = map[string]any{"drainingTimeoutSec": drainSec}
	}
	if rawLog, ok := m["backendLogging"].(map[string]any); ok {
		if enabled, ok := rawLog["enabled"].(bool); ok {
			logCfg := map[string]any{"enabled": enabled}
			if rate, ok := settingInt(rawLog, "sampleRate"); ok {
				logCfg["sampleRate"] = rate
			}
			bpDefault["logging"] = logCfg
		}
	}
	if len(bpDefault) == 0 {
		return nil
	}
	return bpDefault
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

func lowerPathMatches(m map[string]any) []any {
	var matches []any
	if rawExacts, ok := m["exactPaths"].([]any); ok {
		for _, ep := range rawExacts {
			if s, ok := ep.(string); ok && s != "" {
				matches = append(matches, map[string]any{"path": map[string]any{"type": "Exact", "value": s}})
			}
		}
	}
	if rawPrefixes, ok := m["pathPrefixes"].([]any); ok {
		for _, pfx := range rawPrefixes {
			if s, ok := pfx.(string); ok && s != "" {
				matches = append(matches, map[string]any{"path": map[string]any{"type": "PathPrefix", "value": s}})
			}
		}
	}
	if len(matches) == 0 {
		matches = []any{map[string]any{"path": map[string]any{"type": "PathPrefix", "value": "/"}}}
	}
	return matches
}

func lowerHTTPRouteRules(env registry.StackEnvironment, m map[string]any, defaultSvcName any, defaultSvcPort int) []any {
	rawRules, ok := m["rules"].([]any)
	if !ok || len(rawRules) == 0 {
		return []any{map[string]any{
			"matches": lowerPathMatches(m),
			"backendRefs": []any{map[string]any{
				"name": defaultSvcName,
				"port": defaultSvcPort,
			}},
		}}
	}
	var rules []any
	for _, item := range rawRules {
		rm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		rule := map[string]any{
			"matches": lowerPathMatches(rm),
		}
		var filters []any
		isRedirect := false
		if rawRewrite, ok := rm["urlRewrite"].(map[string]any); ok {
			if rwType, ok := rawRewrite["type"].(string); ok && rwType != "" {
				pathCfg := map[string]any{"type": rwType}
				if fp, ok := rawRewrite["replaceFullPath"].(string); ok && fp != "" {
					pathCfg["replaceFullPath"] = fp
				}
				if pm, ok := rawRewrite["replacePrefixMatch"].(string); ok && pm != "" {
					pathCfg["replacePrefixMatch"] = pm
				}
				filters = append(filters, map[string]any{
					"type":       "URLRewrite",
					"urlRewrite": map[string]any{"path": pathCfg},
				})
			}
		}
		if rawRedir, ok := rm["requestRedirect"].(map[string]any); ok {
			redirCfg := map[string]any{}
			if scheme, ok := rawRedir["scheme"].(string); ok && scheme != "" {
				redirCfg["scheme"] = scheme
			}
			if host, ok := rawRedir["hostname"].(string); ok && host != "" {
				redirCfg["hostname"] = host
			}
			if code, ok := settingInt(rawRedir, "statusCode"); ok {
				redirCfg["statusCode"] = code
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
			if rawBackends, ok := rm["backends"].([]any); ok && len(rawBackends) > 0 {
				for _, bItem := range rawBackends {
					bm, ok := bItem.(map[string]any)
					if !ok {
						continue
					}
					svcName := defaultSvcName
					if sn, ok := bm["serviceName"].(string); ok && sn != "" {
						svcName = resname.Suffixed(env, sn, "-")
					}
					bPort := defaultSvcPort
					if bp, ok := settingInt(bm, "port"); ok && bp >= 1 {
						bPort = bp
					}
					bRef := map[string]any{"name": svcName, "port": bPort}
					if w, ok := settingInt(bm, "weight"); ok {
						bRef["weight"] = w
					}
					backends = append(backends, bRef)
				}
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
	containerPort int,
	primaryPortName string,
	primarySvcName any,
	primarySvcPort int,
	defaultHCPath string,
) []*ir.Resource {
	rawExtras, ok := d.Settings["extraRoutes"].([]any)
	if !ok || len(rawExtras) == 0 {
		return nil
	}
	var out []*ir.Resource
	createdServices := map[string]string{}
	for _, item := range rawExtras {
		em, ok := item.(map[string]any)
		if !ok {
			continue
		}
		rName, _ := em["name"].(string)
		if rName == "" {
			continue
		}
		rSlug := legacyName(rName)
		routeFullName := resname.Suffixed(env, rName, "-")

		targetSvcName := primarySvcName
		targetSvcNodeID := d.Name + ".service"
		targetSvcPort := primarySvcPort
		if sp, ok := settingInt(em, "servicePort"); ok && sp >= 1 {
			targetSvcPort = sp
		}

		if extraSvcBase, ok := em["serviceName"].(string); ok && extraSvcBase != "" {
			svcFullName := resname.Suffixed(env, extraSvcBase, "-")
			targetSvcName = svcFullName
			if existingNodeID, exists := createdServices[extraSvcBase]; exists {
				targetSvcNodeID = existingNodeID
			} else {
				svcSlug := legacyName(extraSvcBase)
				svcNodeID := d.Name + ".extra-service." + svcSlug
				createdServices[extraSvcBase] = svcNodeID
				targetSvcNodeID = svcNodeID
				svcPortName := settingString(em, "servicePortName", primaryPortName)
				svcPortEntry := map[string]any{
					"name":       svcPortName,
					"port":       targetSvcPort,
					"targetPort": primaryPortName,
					"protocol":   "TCP",
				}
				if ap, ok := em["serviceAppProtocol"].(string); ok && ap != "" {
					svcPortEntry["appProtocol"] = ap
				}
				out = append(out, &ir.Resource{
					ID:   svcNodeID,
					Type: kubernetes.TypeService,
					Properties: map[string]any{
						"metadata": metadataOf(env, v, d, svcFullName),
						"spec": map[string]any{
							"type":     "ClusterIP",
							"selector": selectorOf(env, d),
							"ports":    []any{svcPortEntry},
						},
					},
				})
			}

			if hcPath := settingString(em, "healthCheckPath", ""); hcPath != "" || em["healthCheckPortSpecification"] != nil {
				if hcPath == "" {
					hcPath = defaultHCPath
				}
				hcPortSpec, _ := em["healthCheckPortSpecification"].(string)
				out = append(out, &ir.Resource{
					ID:        d.Name + ".extra-hc." + rSlug,
					Type:      TypeConfigGroup,
					Phase:     ir.PhaseExposure,
					DependsOn: []string{targetSvcNodeID},
					Properties: map[string]any{
						"objs": []any{map[string]any{
							"apiVersion": "networking.gke.io/v1",
							"kind":       "HealthCheckPolicy",
							"metadata":   metadataOf(env, v, d, resname.Join(targetSvcName, "-hc")),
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

			if bpDefault := lowerBackendPolicyDefault(em); bpDefault != nil {
				out = append(out, &ir.Resource{
					ID:        d.Name + ".extra-bp." + rSlug,
					Type:      TypeConfigGroup,
					Phase:     ir.PhaseExposure,
					DependsOn: []string{targetSvcNodeID},
					Properties: map[string]any{
						"objs": []any{map[string]any{
							"apiVersion": "networking.gke.io/v1",
							"kind":       "GCPBackendPolicy",
							"metadata":   metadataOf(env, v, d, resname.Join(targetSvcName, "-bp")),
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
		if override, ok := em["sectionName"].(string); ok && override != "" {
			secName = override
		}
		if secName != "" {
			parentRef["sectionName"] = secName
		}

		routeSpec := map[string]any{
			"parentRefs": []any{parentRef},
			"rules":      lowerHTTPRouteRules(env, em, targetSvcName, targetSvcPort),
		}
		if hosts, ok := settingStringSlice(em, "hostnames"); ok && len(hosts) > 0 {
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
					"metadata":   metadataOf(env, v, d, routeFullName),
					"spec":       routeSpec,
				}},
			},
		})
	}
	return out
}
