package cbtest;

import net.minecraft.core.BlockPos;
import net.minecraft.core.Direction;
import net.minecraft.core.Registry;
import net.minecraft.core.registries.BuiltInRegistries;
import net.minecraft.core.registries.Registries;
import net.minecraft.resources.Identifier;
import net.minecraft.resources.ResourceKey;
import net.minecraft.world.level.block.*;
import net.minecraft.world.level.block.entity.*;
import net.minecraft.world.level.block.state.*;
import net.minecraft.world.level.storage.*;

/** A block with a state and data of its own, for TestServerMod. */
public class Mod implements net.fabricmc.api.ModInitializer {
	static final Identifier ID = Identifier.fromNamespaceAndPath("cbtest", "odd");
	static BlockEntityType<Data> type;

	static class Odd extends RotatedPillarBlock implements EntityBlock {
		Odd(BlockBehaviour.Properties p) { super(p); }
		public BlockEntity newBlockEntity(BlockPos pos, BlockState state) { return new Data(pos, state); }
	}

	static class Data extends BlockEntity {
		String note = "";
		Data(BlockPos pos, BlockState state) { super(type, pos, state); }
		protected void loadAdditional(ValueInput in) { super.loadAdditional(in); note = in.getStringOr("Note", ""); }
		protected void saveAdditional(ValueOutput out) { super.saveAdditional(out); out.putString("Note", note); }
	}

	public void onInitialize() {
		Block b = Registry.register(BuiltInRegistries.BLOCK, ID,
			new Odd(BlockBehaviour.Properties.of().setId(ResourceKey.create(Registries.BLOCK, ID)).strength(1)));
		type = Registry.register(BuiltInRegistries.BLOCK_ENTITY_TYPE, ID, new BlockEntityType<>(Data::new, java.util.Set.of(b)));
	}
}
