.PHONY: test

test:
	cd overlays/garu && kustomize build . > /dev/null

apply:
	kubectl apply -k overlays/garu/ --server-side --force-conflicts
