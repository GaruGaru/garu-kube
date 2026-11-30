.PHONY: test

test:
	cd overlays/garu && kustomize build . > /dev/null
